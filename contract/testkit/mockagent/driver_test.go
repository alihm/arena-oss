package mockagent

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

func TestListening(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const head = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	write("tcp", head+
		"   0: 00000000:1B59 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1\n"+
		"   1: 0100007F:1B5A 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2\n"+
		"   2: 0100007F:1B5A 0100007F:9C40 01 00000000:00000000 00:00000000 00000000     0        0 3\n")
	write("tcp6", head+
		"   0: 00000000000000000000000000000000:1B5B 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 4\n")
	write("udp", head+
		"   0: 00000000:1B59 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 5\n")
	socks, err := Listening(dir) // no udp6: a namespace without IPv6
	if err != nil {
		t.Fatal(err)
	}
	want := []Socket{{"tcp", "0.0.0.0", 7001}, {"tcp", "127.0.0.1", 7002}, {"tcp", "::", 7003}, {"udp", "0.0.0.0", 7001}}
	if len(socks) != len(want) {
		t.Fatalf("got %v, want %v", socks, want)
	}
	for i := range want {
		if socks[i] != want[i] {
			t.Errorf("socket %d: %v, want %v", i, socks[i], want[i])
		}
	}
	if !socks[0].Wildcard() || socks[1].Wildcard() || !socks[2].Wildcard() {
		t.Error("Wildcard: 0.0.0.0 and :: are, 127.0.0.1 is not")
	}
}

// TestRemoteDrivesTheAgent: the driver API over a plain TCP dial (DockerExec carries the same bytes).
func TestRemoteDrivesTheAgent(t *testing.T) {
	dir := t.TempDir()
	a, err := New(Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Driver())
	defer srv.Close()
	game := httptest.NewServer(a.Handler())
	defer game.Close()
	r := NewRemote(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	})
	defer r.Close()
	ctx := context.Background()
	m, err := r.Allocate(ctx, agentapi.MatchContext{MatchId: "m1", MaxDurationS: 1})
	if err != nil || m.Seq != 1 || m.SlotId == "" {
		t.Fatalf("allocate: %+v, %v", m, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".arena", "match.json")); err != nil {
		t.Errorf("match.json: %v", err)
	}
	if err := r.RequestRestart(ctx, true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, ".arena", "restart")); err != nil || string(b) != "now" {
		t.Errorf("restart file: %q, %v", b, err)
	}
	reply, err := r.Call(ctx, CallRequest{Method: "GET", URL: game.URL + "/v1/allocation?wait=0", Secret: true, TimeoutMs: 2000})
	if err != nil || reply.Status != 200 {
		t.Fatalf("call: %+v, %v", reply, err)
	}
	o, err := r.Observed(ctx)
	if err != nil || len(o.Taken) != 1 || o.Taken[0].Body != "m1" {
		t.Errorf("observed: taken %v, %v", o.Taken, err)
	}
	if err := r.Probe(ctx, "127.0.0.1", []int{game.Listener.Addr().(*net.TCPAddr).Port}, time.Second); err != nil {
		t.Errorf("probe of a listening port: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	if err := r.Probe(ctx, "127.0.0.1", []int{closed}, 300*time.Millisecond); err == nil {
		t.Error("probe of a closed port passed")
	}
	timeout, err := r.Call(ctx, CallRequest{Method: "GET", URL: game.URL + "/v1/allocation?wait=5", TimeoutMs: 200})
	if err != nil || !timeout.TimedOut {
		t.Errorf("a call past its timeout: %+v, %v", timeout, err)
	}
}

// TestGameOwnsArena: with GameUID, .arena/ and every file the agent writes there belong to the game's user, and the
// secret and the slot key stay 0600. The test can only give files to its own user, so that is the game's here.
func TestGameOwnsArena(t *testing.T) {
	dir := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	a, err := New(Config{DataDir: dir, GameUID: &uid, GameGID: &gid})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Allocate(agentapi.MatchContext{MatchId: "m1"}); err != nil {
		t.Fatal(err)
	}
	if err := a.RequestRestart(false); err != nil {
		t.Fatal(err)
	}
	arena := filepath.Join(dir, ".arena")
	for name, perm := range map[string]os.FileMode{"": 0o755, "secret": 0o600, "tls": 0o700, "tls/cert.pem": 0o600,
		"tls/key.pem": 0o600, "match.json": 0o644, "restart": 0o644} {
		st, err := os.Stat(filepath.Join(arena, name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if owner := st.Sys().(*syscall.Stat_t); int(owner.Uid) != uid || int(owner.Gid) != gid || st.Mode().Perm() != perm {
			t.Errorf("%s: %d:%d %v; want %d:%d %v", name, owner.Uid, owner.Gid, st.Mode().Perm(), uid, gid, perm)
		}
	}
	if len(a.CertSHA256()) != 64 {
		t.Errorf("certificate hash %q", a.CertSHA256())
	}
}
