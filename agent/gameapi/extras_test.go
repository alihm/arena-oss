package gameapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// lrig is a slot with no game, whose log batches the test reads.
type lrig struct {
	t       *testing.T
	s       *Slot
	dir     string
	batches chan *natsapi.LogBatch
}

func newLogRig(t *testing.T, cfg Config) *lrig {
	t.Helper()
	r := &lrig{t: t, dir: t.TempDir(), batches: make(chan *natsapi.LogBatch, 256)}
	cfg.SlotID, cfg.DataDir, cfg.Ports = "s1", r.dir, []Port{{23411, 7001}}
	cfg.LogFlush, cfg.DumpScan = 20*time.Millisecond, 20*time.Millisecond
	cfg.Logs = func(b *natsapi.LogBatch) { r.batches <- b }
	cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.s = s
	if err := s.Apply(&natsapi.SlotConfig{Version: "v", GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid())}); err != nil { //nolint:gosec // uid, gid
		t.Fatal(err)
	}
	for _, d := range []string{"logs", "crash"} {
		if err := os.MkdirAll(filepath.Join(r.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; _ = s.Close() })
	// The first look follows files already there from their end: let it pass before the test writes.
	s.AddLog(time.Now(), SourceAgent, "info", "started")
	r.until("the first batch", func(l []string, _ []*natsapi.CrashDump, _ uint64) bool { return slices.Contains(l, "started") })
	return r
}

// until reads batches until cond holds for every line, dump and dropped byte seen so far.
func (r *lrig) until(what string, cond func(lines []string, dumps []*natsapi.CrashDump, dropped uint64) bool) ([]string, []*natsapi.CrashDump, uint64) {
	r.t.Helper()
	var lines []string
	var dumps []*natsapi.CrashDump
	var dropped uint64
	deadline := time.After(5 * time.Second)
	for !cond(lines, dumps, dropped) {
		select {
		case b := <-r.batches:
			for _, l := range b.GetLines() {
				lines = append(lines, l.GetText())
			}
			dumps = append(dumps, b.GetDumps()...)
			dropped += b.GetDroppedBytes()
		case <-deadline:
			r.t.Fatalf("%s: never; lines %q, dumps %v, dropped %d", what, lines, dumps, dropped)
		}
	}
	return lines, dumps, dropped
}

func (r *lrig) write(name, content string, flag int) {
	r.t.Helper()
	f, err := os.OpenFile(filepath.Join(r.dir, name), flag|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		r.t.Fatal(err)
	}
	_ = f.Close()
}

func has(want ...string) func([]string, []*natsapi.CrashDump, uint64) bool {
	return func(lines []string, _ []*natsapi.CrashDump, _ uint64) bool {
		for _, w := range want {
			if !slices.Contains(lines, w) {
				return false
			}
		}
		return true
	}
}

// TestLogsFollowFiles: whole lines only, a rotated file read on where it was, a new one from its start, a
// truncated one from its start again, and nothing sent twice.
func TestLogsFollowFiles(t *testing.T) {
	r := newLogRig(t, Config{})
	r.write("logs/game.log", "a\nb", os.O_APPEND)
	r.until("a", has("a"))
	r.write("logs/game.log", "c\n", os.O_APPEND)
	r.until("bc", has("bc"))
	if err := os.Rename(filepath.Join(r.dir, "logs/game.log"), filepath.Join(r.dir, "logs/game.log.1")); err != nil {
		t.Fatal(err)
	}
	r.write("logs/game.log.1", "e\n", os.O_APPEND)
	r.write("logs/game.log", "d\n", os.O_APPEND)
	lines, _, _ := r.until("d and e", has("d", "e"))
	r.write("logs/game.log", "f\n", os.O_TRUNC)
	more, _, _ := r.until("f", has("f"))
	for _, l := range append(lines, more...) {
		if slices.Contains([]string{"a", "bc", "d", "e"}, l) && strings.Count(strings.Join(append(lines, more...), "\n"), l) > 1 {
			t.Errorf("%q sent twice: %q", l, append(lines, more...))
		}
	}
}

// TestLogsCapped: a line is cut at LogLineBytes, and what goes over LogBytesPerMinute is counted as dropped, not sent.
func TestLogsCapped(t *testing.T) {
	r := newLogRig(t, Config{LogBytesPerMinute: 200, LogLineBytes: 30})
	r.write("logs/game.log", strings.Repeat("x", 50)+"\n", os.O_APPEND)
	r.until("a cut line", has(strings.Repeat("x", 30)))
	r.write("logs/game.log", strings.Repeat(strings.Repeat("y", 20)+"\n", 50), os.O_APPEND)
	lines, _, dropped := r.until("drops", func(_ []string, _ []*natsapi.CrashDump, d uint64) bool { return d > 0 })
	sent := len("started")
	for _, l := range lines {
		sent += len(l)
	}
	if sent > 200 || dropped == 0 {
		t.Errorf("sent %d bytes (cap 200 a minute, with the first line), dropped %d", sent+30, dropped)
	}
}

// TestCrashDumps: a dump is reported once it stops growing, with its hash when it is small enough, and once only.
func TestCrashDumps(t *testing.T) {
	r := newLogRig(t, Config{DumpHashMax: 1000})
	small, big := "core-dump-1", strings.Repeat("z", 2000)
	r.write("crash/a.dmp", small, 0)
	r.write("crash/b.dmp", big, 0)
	_, dumps, _ := r.until("two dumps", func(_ []string, d []*natsapi.CrashDump, _ uint64) bool { return len(d) >= 2 })
	sum := sha256.Sum256([]byte(small))
	for _, d := range dumps {
		switch d.GetName() {
		case "a.dmp":
			if d.GetSha256() != hex.EncodeToString(sum[:]) || d.GetSize() != uint64(len(small)) {
				t.Errorf("a.dmp: %v", d)
			}
		case "b.dmp":
			if d.GetSha256() != "" || d.GetSize() != 2000 {
				t.Errorf("b.dmp over the hash limit: %v", d)
			}
		default:
			t.Errorf("unexpected dump %v", d)
		}
	}
	r.s.AddLog(time.Now(), SourceAgent, "info", "later")
	_, again, _ := r.until("later", has("later"))
	if len(again) != 0 {
		t.Errorf("dumps reported again: %v", again)
	}
}

// TestVolumeUntrusted (arena plan P1.2 T05): the agent, root in a slot, reads the game's log and dump folders as
// untrusted. It follows no link, to a file or a folder, inside the volume or out of it; a FIFO does not hold it; a
// line too long is cut and a flood capped (TestLogsCapped); and it writes nowhere but .arena/.
func TestVolumeUntrusted(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("links", func(t *testing.T) {
		r := newLogRig(t, Config{})
		if err := r.s.WriteSecrets("the-slot-secret", []byte("c"), []byte("k")); err != nil {
			t.Fatal(err)
		}
		for link, to := range map[string]string{
			"logs/out.log": outside, "logs/secret.log": filepath.Join(r.dir, ".arena/secret"),
			"crash/out.dmp": outside, "crash/secret.dmp": filepath.Join(r.dir, ".arena/secret"),
		} {
			if err := os.Symlink(to, filepath.Join(r.dir, link)); err != nil {
				t.Fatal(err)
			}
		}
		if err := syscall.Mkfifo(filepath.Join(r.dir, "logs/fifo.log"), 0o644); err != nil {
			t.Fatal(err)
		}
		r.write("logs/game.log", "real\n", os.O_APPEND)
		lines, dumps, _ := r.until("the real line", has("real"))
		r.write("logs/game.log", "and later\n", os.O_APPEND)
		more, dumps2, _ := r.until("a later line", has("and later"))
		for _, l := range append(lines, more...) {
			if strings.Contains(l, "outside") || strings.Contains(l, "the-slot-secret") {
				t.Errorf("read through a link: %q", l)
			}
		}
		if len(dumps)+len(dumps2) != 0 {
			t.Errorf("dumps through links: %v %v", dumps, dumps2)
		}
	})
	t.Run("linked folders", func(t *testing.T) {
		r := newLogRig(t, Config{LogDir: "logs2", DumpDir: "crash2"})
		real := filepath.Join(r.dir, "real")
		if err := os.MkdirAll(real, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, link := range []string{"logs2", "crash2"} {
			if err := os.Symlink(real, filepath.Join(r.dir, link)); err != nil {
				t.Fatal(err)
			}
		}
		r.write("real/game.log", "via a linked folder\n", os.O_APPEND)
		r.write("real/x.dmp", "dump", 0)
		r.s.AddLog(time.Now(), SourceAgent, "info", "mark")
		time.Sleep(200 * time.Millisecond) // ten looks at each folder
		r.s.AddLog(time.Now(), SourceAgent, "info", "mark2")
		lines, dumps, _ := r.until("mark2", has("mark2"))
		if slices.Contains(lines, "via a linked folder") || len(dumps) != 0 {
			t.Errorf("read through a linked folder: %q %v", lines, dumps)
		}
	})
	t.Run("writes only in .arena", func(t *testing.T) {
		r := newLogRig(t, Config{})
		r.write("logs/game.log", "x\n", os.O_APPEND)
		r.write("crash/c.dmp", "d", 0)
		r.until("x", has("x"))
		r.until("a dump", func(_ []string, d []*natsapi.CrashDump, _ uint64) bool { return len(d) > 0 })
		mine := map[string]bool{".": true, "logs": true, "logs/game.log": true, "crash": true, "crash/c.dmp": true}
		_ = filepath.WalkDir(r.dir, func(p string, _ fs.DirEntry, err error) error {
			rel, _ := filepath.Rel(r.dir, p)
			if err == nil && !mine[rel] && rel != ".arena" && !strings.HasPrefix(rel, ".arena/") {
				t.Errorf("the agent wrote %s", rel)
			}
			return nil
		})
	})
}

// TestAgentExpiryGuard (Architecture › The agent, step 11): no match that could outlast the term without a
// confirmed extension, none once the slot is marked for cancellation, and the slot not Ready meanwhile; the margin
// is a setting applied at once.
func TestAgentExpiryGuard(t *testing.T) {
	r := newRig(t, false)
	r.s.mu.Lock()
	r.s.gameReady = true
	r.s.mu.Unlock()
	now := time.Now()
	base := func(termIn time.Duration, maxMatchS uint32) *natsapi.SlotConfig {
		return &natsapi.SlotConfig{Version: "v", GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), //nolint:gosec // uid, gid
			TermEnd: timestamppb.New(now.Add(termIn)), MaxMatchS: maxMatchS}
	}
	n := 0
	try := func(name string, sc *natsapi.SlotConfig, maxS uint32, want string) {
		t.Helper()
		if err := r.s.Apply(sc); err != nil {
			t.Fatal(err)
		}
		n++
		m := r.match("m"+string(rune('a'+n)), maxS)
		_, reason := r.s.Allocate(m)
		if reason != want {
			t.Errorf("%s: %q, want %q", name, reason, want)
		}
		// Without a build maximum the slot cannot know a match's length before it comes, so Ready says only what
		// the build's maximum or a cancellation rules out.
		if ready := r.s.State().GetReady(); want == "" && reason == "" {
			r.s.end(m.GetMatchId(), "test", 0, nil, "reset")
		} else if ready && (sc.GetMaxMatchS() > 0 || sc.GetCancelling()) {
			t.Errorf("%s: announced Ready", name)
		}
	}
	try("a long term", base(2*time.Hour, 1800), 60, "")
	try("too short for the build's maximum and the margin", base(40*time.Minute, 1800), 60, TermEnding)
	ext := base(40*time.Minute, 1800)
	ext.ExtensionConfirmed = true
	try("an extension confirmed", ext, 60, "")
	cancel := base(2*time.Hour, 1800)
	cancel.Cancelling = true
	try("marked for cancellation", cancel, 60, Cancelling)
	try("the match's own maximum when the build sets none", base(20*time.Minute, 0), 60, "")
	try("and too long for it", base(20*time.Minute, 0), 600, TermEnding)
	short := base(40*time.Minute, 1800)
	short.Settings = &natsapi.AgentSettings{ExpiryMargin: durationpb.New(time.Minute)}
	try("a one-minute margin", short, 60, "")
	try("no term: no guard", &natsapi.SlotConfig{Version: "v", GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid())}, 60, "") //nolint:gosec // uid, gid
}

// TestSettingsApplied: the slot config's settings replace the defaults at once, unset ones keep them, and a new
// config without settings brings the defaults back.
func TestSettingsApplied(t *testing.T) {
	r := newRig(t, true)
	def := r.s.settings()
	ev := uint32(7)
	if err := r.s.Apply(&natsapi.SlotConfig{Version: "v2", GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Settings: &natsapi.AgentSettings{ //nolint:gosec // uid, gid
		Watchdog: durationpb.New(time.Minute), Heartbeat: durationpb.New(2 * time.Second), EventsPerSecond: &ev}}); err != nil {
		t.Fatal(err)
	}
	got := r.s.settings()
	if got.watchdog != time.Minute || got.heartbeat != 2*time.Second || got.events != 7 || got.confirm != def.confirm {
		t.Errorf("settings %+v", got)
	}
	r.apply(natsapi.SlotConfig_RECYCLE_RESET)
	if r.s.settings() != def {
		t.Errorf("defaults not back: %+v", r.s.settings())
	}
}

// TestMatchJSONInspect: inspect returns match.json as written while a match is held, nothing once it ended, and
// never what a link or a FIFO the game put in its place leads to (plan P1.2 D32).
func TestMatchJSONInspect(t *testing.T) {
	r := newRig(t, false)
	if err := r.s.Apply(&natsapi.SlotConfig{Version: "v", GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid())}); err != nil { //nolint:gosec // uid, gid
		t.Fatal(err)
	}
	r.s.mu.Lock()
	r.s.gameReady = true
	r.s.mu.Unlock()
	if b, err := r.s.MatchJSON(); b != nil || err != nil {
		t.Fatalf("before a match: %q %v", b, err)
	}
	m := r.match("m1", 60)
	if _, reason := r.s.Allocate(m); reason != "" {
		t.Fatal(reason)
	}
	b, err := r.s.MatchJSON()
	written, _ := os.ReadFile(filepath.Join(r.dir, ".arena/match.json"))
	if err != nil || !strings.Contains(string(b), `"m1"`) || string(b) != string(written) {
		t.Fatalf("while held: %q %v", b, err)
	}
	match := filepath.Join(r.dir, ".arena/match.json")
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func() error{
		"a link out of the volume": func() error { return os.Symlink(outside, match) },
		"a link to the secret":     func() error { return os.Symlink(filepath.Join(r.dir, ".arena/secret"), match) },
		"a FIFO":                   func() error { return syscall.Mkfifo(match, 0o644) },
	} {
		_ = os.Remove(match)
		if err := plant(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if b, err := r.s.MatchJSON(); err == nil || len(b) != 0 {
				t.Errorf("%s: %q %v, want a refusal", name, b, err)
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: blocked", name)
		}
	}
	_ = os.Remove(match)
	r.s.end("m1", "test", 0, nil, "reset")
	if b, err := r.s.MatchJSON(); b != nil || err != nil {
		t.Fatalf("after the match: %q %v", b, err)
	}
}
