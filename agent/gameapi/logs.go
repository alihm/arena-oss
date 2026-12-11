package gameapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The game's logs and crash dumps (Architecture › The agent, step 9; arena plan P1.2 T05, D26). The agent reads
// the log files the game writes to GAME_LOG_DIR, takes the SDK's lines from POST /v1/logs and its own from
// AddLog, and sends them in batches on slot.<id>.logs, at most LogBytesPerMinute per match per minute; the rest is
// counted as dropped. It reports each crash dump it finds in GAME_DUMP_DIR once the file stops growing, and never
// uploads it. Both folders are the game's, so they are read as the rest of the volume is: through s.root, never
// through a link (openRegular), and only so much of them.

// maxBatchText bounds the text of one LogBatch, well under NATS's default 1 MB payload.
const maxBatchText = 256 << 10

// The scan bounds what one look at a folder reads: at most this many entries per file it may follow.
const entriesPerFile = 8

// fingerprint is how many bytes before a file's offset the agent keeps, to tell a file rewritten in place (truncated
// and written again to the same size or more) from one that grew.
const fingerprint = 64

// Sources of log lines (agent.v1.LogBatch.LogLine.source).
const (
	SourceSDK   = "sdk"
	SourceAgent = "agent"
	sourceFile  = "file:"
)

type logs struct {
	s *Slot

	mu      sync.Mutex
	pending map[string][]*natsapi.LogBatch_LogLine // by match ("" for none)
	used    map[string]*budget
	dropped map[string]*drops
	dumps   []*natsapi.CrashDump

	// read by the logs goroutine only
	files    []*logFile
	primed   bool // the first scan ran: files already there are followed from their end
	seen     []*dumpFile
	nextDump time.Time
}

type budget struct {
	start time.Time
	used  int
}

type drops struct {
	lines uint32
	bytes uint64
}

type logFile struct {
	name    string
	fi      os.FileInfo
	offset  int64
	partial []byte
	last    []byte // the bytes just before offset
}

type dumpFile struct {
	name     string
	fi       os.FileInfo
	reported bool
}

func newLogs(s *Slot) *logs {
	return &logs{s: s, pending: map[string][]*natsapi.LogBatch_LogLine{}, used: map[string]*budget{},
		dropped: map[string]*drops{}}
}

// AddLog queues one line from source ("agent", "sdk" or a file), within the cap of the match the slot holds.
func (s *Slot) AddLog(at time.Time, source, level, text string) {
	t := s.settings()
	s.logs.add(s.current(), at, source, level, text, t)
}

// current is the match the slot holds, if it holds exactly one.
func (s *Slot) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.matches) != 1 {
		return ""
	}
	for id := range s.matches {
		return id
	}
	return ""
}

func (l *logs) add(match string, at time.Time, source, level, text string, t tunables) {
	if len(text) > t.logLineBytes {
		text = text[:t.logLineBytes]
	}
	text = strings.ToValidUTF8(text, "�")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left(match, at, t) < len(text) {
		d := l.drops(match)
		d.lines++
		d.bytes += uint64(len(text))
		return
	}
	l.used[match].used += len(text)
	l.pending[match] = append(l.pending[match], &natsapi.LogBatch_LogLine{At: timestamppb.New(at), Source: source,
		Level: level, Text: text})
}

// left is what match may still send this minute. l.mu is held.
func (l *logs) left(match string, now time.Time, t tunables) int {
	b := l.used[match]
	if b == nil || now.Sub(b.start) >= time.Minute {
		b = &budget{start: now}
		l.used[match] = b
	}
	return t.logPerMinute - b.used
}

func (l *logs) drops(match string) *drops {
	d := l.dropped[match]
	if d == nil {
		d = &drops{}
		l.dropped[match] = d
	}
	return d
}

// run reads the game's logs every LogFlush and sends what it has, and looks for crash dumps every DumpScan, until
// ctx ends.
func (l *logs) run(ctx context.Context) {
	for {
		t := l.s.settings()
		l.tail(t)
		if now := l.s.cfg.Now(); !now.Before(l.nextDump) {
			l.scanDumps(t)
			l.nextDump = now.Add(t.dumpScan)
		}
		l.flush()
		select {
		case <-ctx.Done():
			l.flush()
			return
		case <-time.After(t.logFlush):
		}
	}
}

// flush sends the queued lines, drops and dumps, one or more batches per match.
func (l *logs) flush() {
	l.mu.Lock()
	pending, dropped, dumps := l.pending, l.dropped, l.dumps
	l.pending, l.dropped, l.dumps = map[string][]*natsapi.LogBatch_LogLine{}, map[string]*drops{}, nil
	l.mu.Unlock()
	matches := map[string]bool{}
	for m := range pending {
		matches[m] = true
	}
	for m := range dropped {
		matches[m] = true
	}
	for _, d := range dumps {
		matches[d.GetMatchId()] = true
	}
	for m := range matches {
		b := &natsapi.LogBatch{SlotId: l.s.cfg.SlotID, MatchId: m}
		if d := dropped[m]; d != nil {
			b.DroppedLines, b.DroppedBytes = d.lines, d.bytes
		}
		for _, d := range dumps {
			if d.GetMatchId() == m {
				b.Dumps = append(b.Dumps, d)
			}
		}
		size := 0
		for _, line := range pending[m] {
			if size+len(line.GetText()) > maxBatchText && len(b.Lines) > 0 {
				l.s.cfg.Logs(b)
				b, size = &natsapi.LogBatch{SlotId: l.s.cfg.SlotID, MatchId: m}, 0
			}
			b.Lines = append(b.Lines, line)
			size += len(line.GetText())
		}
		l.s.cfg.Logs(b)
	}
}

// tail reads what the game added to its log files since the last look. A file is known by its identity, not its
// name, so a rotated file is read on from where it was, a new one from its start, and a truncated one from its
// start again; files there at the first look are followed from their end, so a restarted agent sends nothing twice.
// What does not fit the match's budget is skipped and counted as dropped.
func (l *logs) tail(t tunables) {
	names := l.s.regularFiles(l.s.cfg.LogDir, t.logMaxFiles)
	var kept []*logFile
	match := l.s.current()
	for _, name := range names {
		f, fi, err := l.s.openRegular(path.Join(l.s.cfg.LogDir, name))
		if err != nil {
			continue
		}
		lf := l.known(fi)
		if lf == nil {
			lf = &logFile{}
			if !l.primed {
				lf.offset = fi.Size()
			}
		}
		if fi.Size() < lf.offset || lf.rewritten(f, fi) {
			lf.offset, lf.partial, lf.last = 0, nil, nil
		}
		lf.name, lf.fi = name, fi
		l.read(f, lf, match, t)
		_ = f.Close()
		kept = append(kept, lf)
	}
	l.files, l.primed = kept, true
}

// rewritten reports whether the bytes before lf's offset changed since they were read: the file was truncated and
// written again. It reads them only when the file was modified.
func (lf *logFile) rewritten(f *os.File, fi os.FileInfo) bool {
	if lf.fi == nil || len(lf.last) == 0 || fi.ModTime().Equal(lf.fi.ModTime()) {
		return false
	}
	b := make([]byte, len(lf.last))
	n, err := f.ReadAt(b, lf.offset-int64(len(lf.last)))
	return n != len(b) || (err != nil && !errors.Is(err, io.EOF)) || !bytes.Equal(b, lf.last)
}

func (l *logs) known(fi os.FileInfo) *logFile {
	for _, lf := range l.files {
		if os.SameFile(lf.fi, fi) {
			return lf
		}
	}
	return nil
}

// read sends the whole lines added to lf since its offset, within the match's budget.
func (l *logs) read(f *os.File, lf *logFile, match string, t tunables) {
	now := l.s.cfg.Now()
	l.mu.Lock()
	room := max(l.left(match, now, t), 0) + t.logLineBytes
	l.mu.Unlock()
	avail := lf.fi.Size() - lf.offset
	n := min(avail, int64(room))
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, lf.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	buf = buf[:got]
	lf.offset += int64(got)
	lf.last = append(lf.last, buf...)
	lf.last = append([]byte(nil), lf.last[max(len(lf.last)-fingerprint, 0):]...)
	if skipped := avail - int64(got); skipped > 0 { // over the budget: skip to the end
		l.mu.Lock()
		l.drops(match).bytes += uint64(skipped)
		l.mu.Unlock()
		lf.offset, lf.partial, lf.last = lf.fi.Size(), nil, nil
	}
	data := append(lf.partial, buf...)
	lf.partial = nil
	source := sourceFile + lf.name
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		l.add(match, now, source, "", strings.TrimSuffix(string(data[:i]), "\r"), t)
		data = data[i+1:]
	}
	if len(data) > t.logLineBytes { // a line too long to wait for: send what fits
		l.add(match, now, source, "", string(data), t)
		data = nil
	}
	lf.partial = append([]byte(nil), data...)
}

// scanDumps reports the crash dumps in DumpDir that stopped growing since the last look.
func (l *logs) scanDumps(t tunables) {
	names := l.s.regularFiles(l.s.cfg.DumpDir, t.logMaxFiles)
	var kept []*dumpFile
	match := l.s.current()
	for _, name := range names {
		f, fi, err := l.s.openRegular(path.Join(l.s.cfg.DumpDir, name))
		if err != nil {
			continue
		}
		var df *dumpFile
		for _, d := range l.seen {
			if os.SameFile(d.fi, fi) {
				df = d
			}
		}
		switch {
		case df == nil:
			df = &dumpFile{name: name, fi: fi}
		case !df.reported && df.fi.Size() == fi.Size() && df.fi.ModTime().Equal(fi.ModTime()):
			l.report(f, name, fi, match, t)
			df.reported = true
		default:
			df.fi = fi
		}
		_ = f.Close()
		kept = append(kept, df)
	}
	l.seen = kept
}

func (l *logs) report(f *os.File, name string, fi os.FileInfo, match string, t tunables) {
	d := &natsapi.CrashDump{Name: name, Size: uint64(max(fi.Size(), 0)), Modified: timestamppb.New(fi.ModTime()),
		MatchId: match}
	if fi.Size() <= t.dumpHashMax {
		h := sha256.New()
		if _, err := io.Copy(h, io.LimitReader(f, fi.Size())); err == nil {
			d.Sha256 = hex.EncodeToString(h.Sum(nil))
		}
	}
	l.s.cfg.Log.Warn("the game left a crash dump", "name", name, "size", fi.Size(), "match", match)
	l.mu.Lock()
	l.dumps = append(l.dumps, d)
	l.mu.Unlock()
}

// regularFiles lists up to n regular files directly in dir, a real folder of the volume (not a link). It looks at
// no more than entriesPerFile*n entries.
func (s *Slot) regularFiles(dir string, n int) []string {
	f, err := s.root.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	li, lerr := s.root.Lstat(dir)
	if err != nil || lerr != nil || !li.IsDir() || !os.SameFile(fi, li) {
		return nil
	}
	entries, err := f.ReadDir(entriesPerFile * n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && len(names) < n {
			names = append(names, e.Name())
		}
	}
	return names
}

// openRegular opens name in the volume for reading only if it is a regular file that is not reached through a
// link: os.Root follows links that stay inside the volume, so the open file must be the file Lstat finds at name.
// O_NONBLOCK keeps a FIFO from holding the agent.
func (s *Slot) openRegular(name string) (*os.File, os.FileInfo, error) {
	f, err := s.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	li, lerr := s.root.Lstat(name)
	if err != nil || lerr != nil || !fi.Mode().IsRegular() || !li.Mode().IsRegular() || !os.SameFile(fi, li) {
		_ = f.Close()
		return nil, nil, &fs.PathError{Op: "open", Path: name, Err: errors.New("not a regular file of the volume")}
	}
	return f, fi, nil
}
