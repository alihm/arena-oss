package gameapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

const wait = 10 * time.Second

// rig is a slot's game side served over HTTP, with its events, the calls the game made, and a seat key.
type rig struct {
	t      *testing.T
	s      *Slot
	url    string
	events chan *natsapi.MatchEvent
	rec    *mockagent.Recorder
	key    *ecdsa.PrivateKey
	port   int
	dir    string
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func newRig(t *testing.T, apply bool) *rig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk, _ := jointoken.PublicJWK(&key.PublicKey, "k1")
	raw, _ := json.Marshal(jwk)
	r := &rig{t: t, events: make(chan *natsapi.MatchEvent, 32), rec: &mockagent.Recorder{}, key: key,
		port: freePort(t), dir: t.TempDir()}
	r.s, err = New(Config{SlotID: "s1", DataDir: r.dir, GameHost: "127.0.0.1", Ports: []Port{{r.port, r.port}},
		HeartbeatEvery: 100 * time.Millisecond, Watchdog: 600 * time.Millisecond, ConfirmWithin: 2 * time.Second,
		HelloWithin: 500 * time.Millisecond, ProbeEvery: 50 * time.Millisecond, MaxWait: time.Second,
		Keys:   func(_ context.Context, kid string) (json.RawMessage, bool) { return raw, kid == "k1" },
		Events: func(e *natsapi.MatchEvent) { r.events <- e },
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.s.Close() })
	srv := httptest.NewServer(r.rec.Wrap(r.s.Handler()))
	t.Cleanup(srv.Close)
	r.url = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = r.s.Run(ctx) }()
	if apply {
		r.apply(natsapi.SlotConfig_RECYCLE_RESET)
	}
	return r
}

func (r *rig) apply(recycle natsapi.SlotConfig_Recycle) {
	r.t.Helper()
	if err := r.s.Apply(&natsapi.SlotConfig{Version: "v1", Recycle: recycle, GameUid: uint32(os.Getuid()), //nolint:gosec // a uid
		GameGid: uint32(os.Getgid()), Readiness: natsapi.SlotConfig_READINESS_PROBE}); err != nil { //nolint:gosec // a gid
		r.t.Fatal(err)
	}
}

// game runs the mock game against the rig until the test ends.
func (r *rig) game(level int, mis mockgame.Misbehaviour) chan int {
	return r.gameFor(level, mis, 500*time.Millisecond)
}

// gameFor is game with matches that last d.
func (r *rig) gameFor(level int, mis mockgame.Misbehaviour, d time.Duration) chan int {
	r.t.Helper()
	g, err := mockgame.New(mockgame.Config{Level: level, Ports: []int{r.port}, Host: "127.0.0.1", DataDir: r.dir,
		AgentURL: r.url, MatchDuration: d, Poll: 50 * time.Millisecond, AllocationWait: 1,
		Misbehave: mis})
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	exit := make(chan int, 1)
	go func() { code, _ := g.Run(ctx); exit <- code }()
	r.t.Cleanup(func() {
		cancel()
		select {
		case <-exit:
		case <-time.After(wait):
		}
	})
	return exit
}

func (r *rig) seat(match, player string) string {
	tok, err := jointoken.Sign(r.key, "k1", jointoken.Claims{Issuer: jointoken.Issuer, Slot: "s1", Player: player,
		Match: match, Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		r.t.Fatal(err)
	}
	return tok
}

func (r *rig) match(id string, maxS uint32) *natsapi.Match {
	return &natsapi.Match{MatchId: id, MatchToken: "mt", Port: uint32(r.port), ContainerPort: uint32(r.port), //nolint:gosec // a port
		MaxDurationS: maxS, AllocatedAt: timestamppb.Now(), Players: []*natsapi.Player{
			{PlayerId: "p1", Seat: r.seat(id, "p1")}, {PlayerId: "p2", Seat: r.seat(id, "someone-else")}}}
}

// until waits for cond on the slot's state.
func (r *rig) until(what string, cond func(*natsapi.Game) bool) {
	r.t.Helper()
	deadline := time.Now().Add(wait)
	for !cond(r.s.State()) {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s: never (state %v)", what, r.s.State())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// allocate hands out m once the slot is ready.
func (r *rig) allocate(m *natsapi.Match) agentapi.MatchContext {
	r.t.Helper()
	r.until("ready", func(g *natsapi.Game) bool { return g.GetReady() })
	c, reason := r.s.Allocate(m)
	if reason != "" {
		r.t.Fatalf("allocate %s: %s", m.GetMatchId(), reason)
	}
	return c
}

// event waits for the next event of matchID.
func (r *rig) event(matchID string) *natsapi.MatchEvent {
	r.t.Helper()
	for {
		select {
		case e := <-r.events:
			if e.GetMatchId() == matchID {
				return e
			}
		case <-time.After(wait):
			r.t.Fatalf("no event for %s", matchID)
		}
	}
}

// TestLevel1Match: a level 1 game takes a match through the long-poll and match.json, confirms it, the agent admits
// the player whose seat it signed and refuses the other with the contract's reason, the heartbeats list the match,
// and match/ended gets reset and ends the match with its results (plan P1.2 T04, D20–D22).
func TestLevel1Match(t *testing.T) {
	r := newRig(t, true)
	r.game(1, mockgame.Misbehaviour{})
	c := r.allocate(r.match("m1", 30))
	if c.SlotId != "s1" || c.Contract != testkit.Contract || c.Seq != 1 || len(c.Players) != 2 {
		t.Errorf("match context %+v", c)
	}
	if e := r.event("m1"); e.GetConfirmed() == nil {
		t.Fatalf("first event %v, want confirmed", e)
	}
	e := r.event("m1")
	if e.GetEnded() == nil || e.GetEnded().GetNext() != string(agentapi.Reset) || len(e.GetEnded().GetResultsJson()) == 0 {
		t.Fatalf("event %v, want ended with reset and results", e)
	}
	o := r.rec.Observed()
	verdicts := map[string]agentapi.JoinVerdict{}
	for _, j := range o.Joins {
		verdicts[j.Body.Request.PlayerId] = j.Body.Verdict
	}
	if !verdicts["p1"].Ok || verdicts["p2"].Ok || verdicts["p2"].Reason == nil || *verdicts["p2"].Reason != jointoken.WrongPlayer {
		t.Errorf("verdicts %+v", verdicts)
	}
	if !slices.ContainsFunc(o.Heartbeats, func(h mockagent.Timed[agentapi.Heartbeat]) bool {
		n, ok := testkit.Players(h.Body, "m1")
		return ok && n == 1
	}) {
		t.Errorf("no heartbeat listed m1 with its one admitted player: %+v", o.Heartbeats)
	}
	if _, err := os.Stat(filepath.Join(r.dir, ".arena", "match.json")); !os.IsNotExist(err) {
		t.Errorf("match.json outlived its match: %v", err)
	}
	// reset: the same process takes the next match
	r.allocate(r.match("m2", 30))
	if e := r.event("m2"); e.GetConfirmed() == nil {
		t.Errorf("m2: %v", e)
	}
}

// TestLevel0Match: a game that never says hello runs at level 0: Ready when its port answers, its match from
// match.json, confirmed by a probe, ended by .arena/ended with the results it wrote, after which it exits.
func TestLevel0Match(t *testing.T) {
	r := newRig(t, true)
	exit := r.game(0, mockgame.Misbehaviour{})
	r.allocate(r.match("m1", 30))
	if e := r.event("m1"); e.GetConfirmed() == nil {
		t.Fatalf("%v, want confirmed", e)
	}
	e := r.event("m1")
	if e.GetEnded().GetReason() != "ended_file" || e.GetEnded().GetNext() != string(agentapi.Exit) {
		t.Fatalf("%v, want ended by its file", e)
	}
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("the game exited %d", code)
		}
	case <-time.After(wait):
		t.Fatal("the level 0 game did not exit after its match")
	}
	if g := r.s.State(); g.GetReady() || g.GetLevel() != 0 {
		t.Errorf("state after the match %v: not ready until the game comes back", g)
	}
}

// TestLevel0MaxDuration: a level 0 game that does not end its match by maxDurationS is asked to restart at once.
func TestLevel0MaxDuration(t *testing.T) {
	r := newRig(t, true)
	r.gameFor(0, mockgame.Misbehaviour{IgnoreMaxDuration: true}, wait) // plays past its 1 s maximum
	m := r.match("m1", 1)
	r.allocate(m)
	r.event("m1") // confirmed
	if e := r.event("m1"); e.GetEnded().GetReason() != "max_duration" {
		t.Fatalf("%v, want ended at its maximum duration", e)
	}
	if b, err := os.ReadFile(filepath.Join(r.dir, ".arena", "restart")); err != nil || string(b) != "now" {
		t.Errorf("restart file %q (%v), want now", b, err)
	}
}

// TestWatchdog: a level 1 game that holds a match and stops sending heartbeats is reported, its match ends and it
// is asked to restart (Architecture › The agent, step 7).
func TestWatchdog(t *testing.T) {
	r := newRig(t, true)
	r.gameFor(1, mockgame.Misbehaviour{SkipHeartbeats: true}, wait)
	r.allocate(r.match("m1", 30))
	r.event("m1") // confirmed
	if e := r.event("m1"); e.GetWatchdog() == nil {
		t.Fatalf("%v, want the watchdog", e)
	}
	if e := r.event("m1"); e.GetEnded().GetReason() != "watchdog" || e.GetEnded().GetNext() != string(agentapi.Restart) {
		t.Fatalf("%v, want ended by the watchdog", e)
	}
	if g := r.s.State(); g.GetReady() {
		t.Error("ready while a restart is pending")
	}
}

// TestUnconfirmed: a match the game does not confirm in time fails and frees its port.
func TestUnconfirmed(t *testing.T) {
	r := newRig(t, true)
	r.gameFor(1, mockgame.Misbehaviour{NoConfirm: true}, wait)
	r.allocate(r.match("m1", 30))
	if e := r.event("m1"); e.GetFailed().GetReason() != "not_confirmed" {
		t.Fatalf("%v, want failed", e)
	}
	if g := r.s.State(); len(g.GetMatches()) != 0 {
		t.Errorf("matches %v after the failure", g.GetMatches())
	}
}

// TestAllocateRefusals: each reason the agent refuses a match for.
func TestAllocateRefusals(t *testing.T) {
	r := newRig(t, false)
	if _, reason := r.s.Allocate(r.match("m1", 30)); reason != NoConfig {
		t.Errorf("before the config: %q", reason)
	}
	r.apply(natsapi.SlotConfig_RECYCLE_RESET)
	if _, reason := r.s.Allocate(r.match("m1", 30)); reason != NotReady {
		t.Errorf("before the game is ready: %q", reason)
	}
	r.game(1, mockgame.Misbehaviour{NoConfirm: true})
	r.allocate(r.match("m1", 30))
	for name, c := range map[string]struct {
		m    *natsapi.Match
		want string
	}{
		"duplicate":  {r.match("m1", 30), Duplicate},
		"port busy":  {r.match("m2", 30), PortBusy},
		"other port": {func() *natsapi.Match { m := r.match("m3", 30); m.Port = 1; return m }(), BadRequest},
		"no maximum": {r.match("m4", 0), BadRequest},
	} {
		if _, reason := r.s.Allocate(c.m); reason != c.want {
			t.Errorf("%s: %q, want %q", name, reason, c.want)
		}
	}
	if err := r.s.SetDrain(true); err != nil {
		t.Fatal(err)
	}
	if _, reason := r.s.Allocate(r.match("m5", 30)); reason != Draining {
		t.Errorf("draining: %q", reason)
	}
	if _, err := os.Stat(filepath.Join(r.dir, ".arena", "drain")); err != nil {
		t.Errorf("no drain file: %v", err)
	}
}

// TestVolumeConfined: the agent, root in a slot, never follows the game's symbolic links out of the volume: a
// link planted where it writes match.json, or in place of .arena/ itself (plan P1.2 T05's untrusted volume rule).
func TestVolumeConfined(t *testing.T) {
	r := newRig(t, true)
	outside := filepath.Join(t.TempDir(), "agent-secret")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(r.dir, ".arena", "match.json.tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(r.dir, ".arena", "ended")); err != nil {
		t.Fatal(err)
	}
	r.s.mu.Lock()
	r.s.gameReady = true
	r.s.mu.Unlock()
	if _, reason := r.s.Allocate(r.match("m1", 30)); reason != "" {
		t.Fatalf("allocate: %s", reason)
	}
	if ended, results := r.s.takeEnded(); !ended || results != nil {
		t.Errorf("a linked ended file was read: %v %s", ended, results)
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Fatalf("the agent wrote through the game's link: %q", b)
	}
	if err := os.RemoveAll(filepath.Join(r.dir, ".arena")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(r.dir, ".arena")); err != nil {
		t.Fatal(err)
	}
	if err := r.s.WriteSecrets("s3cret", []byte("c"), []byte("k")); err == nil {
		t.Error("the agent wrote its secrets through a linked .arena/")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(outside), "secret")); err == nil {
		t.Error("the secret landed outside the volume")
	}
}
