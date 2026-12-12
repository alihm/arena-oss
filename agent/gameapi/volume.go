package gameapi

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// The files of .arena/ (Architecture › Game server contract, Shared volume layout).
const (
	arenaDir    = ".arena"
	matchFile   = "match.json"
	drainFile   = "drain"
	restartFile = "restart"
	readyFile   = "ready"
	endedFile   = "ended"
	secretFile  = "secret"
	tlsDir      = "tls"
)

// The modes of what the agent writes: the game reads them all, and only the secret and the TLS files are private.
const (
	dirMode     = 0o755
	publicMode  = 0o644
	privateMode = 0o600
)

// maxEnded caps the results a level 0 game leaves in .arena/ended (Architecture › Security, limits and failures:
// bodies are capped at 1 MB).
const maxEnded = 1 << 20

// The game's volume is untrusted: the game owns .arena/ and may put a symbolic link anywhere in it, while the agent
// runs as root. Every access therefore goes through s.root, an os.Root at the volume, which refuses any path that
// leads out of it (Architecture › Threats from untrusted Flux nodes; arena plan P1.2 T05).

func arena(name ...string) string { return path.Join(append([]string{arenaDir}, name...)...) }

// prepareVolume makes .arena/ and gives it, and every file the agent wrote there, to the game's user, so a game
// that runs as that user reads its secret and certificate (mode 0600) and writes ready and ended (arena plan P1.2
// D16). uid and gid 0 leave everything root's.
func (s *Slot) prepareVolume(uid, gid int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.root.MkdirAll(arenaDir, dirMode); err != nil {
		return err
	}
	s.uid, s.gid = uid, gid
	return fs.WalkDir(s.root.FS(), arenaDir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return s.root.Lchown(p, uid, gid)
	})
}

// write writes .arena/<name> through a temporary file and a rename, owned by the game's user. s.mu is held.
func (s *Slot) write(name string, b []byte, mode os.FileMode) error {
	if err := s.root.MkdirAll(path.Dir(arena(name)), dirMode); err != nil {
		return err
	}
	tmp := arena(name + ".tmp")
	if err := s.root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := s.root.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := s.root.Lchown(tmp, s.uid, s.gid); err != nil {
		return err
	}
	return s.root.Rename(tmp, arena(name))
}

// WriteSecrets writes the slot secret and the TLS key and certificate to .arena/ (0600), where the game reads them
// whatever its level (Architecture › Per-deployment secrets and TLS).
func (s *Slot) WriteSecrets(secret string, cert, key []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, b := range map[string][]byte{secretFile: []byte(secret), path.Join(tlsDir, "cert.pem"): cert,
		path.Join(tlsDir, "key.pem"): key} {
		if err := s.write(name, b, privateMode); err != nil {
			return err
		}
	}
	return s.root.Lchown(arena(tlsDir), s.uid, s.gid)
}

// WriteNextTLS writes the next certificate and key, which fleet mints at day 10, to .arena/tls/cert.next.pem and
// key.next.pem (0600), or removes them when cert is empty: the next pair became the current one (Architecture ›
// Per-deployment secrets and TLS, Rotation). The game loads them itself; the agent calls no tls/reload before the
// control API's client (arena plan P1.3 D17).
func (s *Slot) WriteNextTLS(cert, key []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, b := range map[string][]byte{path.Join(tlsDir, "cert.next.pem"): cert, path.Join(tlsDir, "key.next.pem"): key} {
		if len(cert) == 0 {
			if err := s.root.Remove(arena(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		if err := s.write(name, b, privateMode); err != nil {
			return err
		}
	}
	return nil
}

// writeMatch writes match.json for a level 0 game, and for any game that reads it. s.mu is held.
func (s *Slot) writeMatch(m agentapi.MatchContext) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.write(matchFile, b, publicMode)
}

// removeMatch removes match.json if it holds matchID, so a restarted game does not play it again. s.mu is held.
func (s *Slot) removeMatch(matchID string) {
	var m agentapi.MatchContext
	if b, err := s.read(matchFile); err == nil && json.Unmarshal(b, &m) == nil && m.MatchId == matchID {
		_ = s.root.Remove(arena(matchFile))
	}
}

// flagFile writes .arena/<name> with content, or removes it.
func (s *Slot) flagFile(name string, on bool, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !on {
		if err := s.root.Remove(arena(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return s.write(name, []byte(content), publicMode)
}

// exists reports whether .arena/<name> exists.
func (s *Slot) exists(name string) bool {
	_, err := s.root.Lstat(arena(name))
	return err == nil
}

// read reads a regular file of .arena/, at most maxEnded bytes of it, never through a link (openRegular).
func (s *Slot) read(name string) ([]byte, error) {
	f, _, err := s.openRegular(arena(name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxEnded))
}

// MatchJSON returns .arena/match.json as the agent wrote it, or nil while the slot holds no match (plan P1.2 D32).
// The game may have replaced it: anything but a regular file of the volume is refused, and at most maxEnded bytes are
// read.
func (s *Slot) MatchJSON() ([]byte, error) {
	if !s.exists(matchFile) {
		return nil, nil
	}
	return s.read(matchFile)
}

// takeEnded reads and removes a level 0 game's .arena/ended: whether it was there, and the results JSON it holds.
func (s *Slot) takeEnded() (bool, json.RawMessage) {
	if !s.exists(endedFile) {
		return false, nil
	}
	b, err := s.read(endedFile)
	_ = s.root.Remove(arena(endedFile))
	if t := strings.TrimSpace(string(b)); err == nil && t != "" && json.Valid([]byte(t)) {
		return true, json.RawMessage(t)
	}
	return true, nil
}
