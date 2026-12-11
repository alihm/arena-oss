package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/examples/echo-game/wire"
)

// The echo game against the mock agent, in-process (plan P1.2 T07): seats, echoes, leaving, the match's end and
// what the agent says after it. conformance_test.go runs it through the conformance suite.

const (
	beat = 50 * time.Millisecond
	wait = 10 * time.Second
)

type echo struct {
	agent *mockagent.Agent
	ports []int
	exit  chan int
}

func start(t *testing.T, ports int, agentCfg mockagent.Config) *echo {
	t.Helper()
	agentCfg.HeartbeatMs = int(beat / time.Millisecond)
	a, err := mockagent.New(agentCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	e := &echo{agent: a, exit: make(chan int, 1)}
	for range ports {
		e.ports = append(e.ports, freeUDPPort(t))
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		code, err := run(ctx, config{AgentURL: srv.URL, Ports: e.ports, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			IdleAfter: 20 * beat, AllocationWait: 1, RetryEvery: beat})
		if err != nil && ctx.Err() == nil {
			t.Errorf("run: %v", err)
		}
		e.exit <- code
	}()
	e.waitFor(t, "ready", func(o mockagent.Observations) bool { return len(o.Readies) > 0 })
	return e
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func (e *echo) waitFor(t *testing.T, what string, cond func(mockagent.Observations) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := e.agent.WaitFor(ctx, cond); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func (e *echo) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case c := <-e.exit:
		return c
	case <-time.After(wait):
		t.Fatal("the game did not exit")
		return -1
	}
}

// allocate hands the game a match; "!name" is a player with a bad seat.
func (e *echo) allocate(t *testing.T, id string, maxDuration time.Duration, players ...string) agentapi.MatchContext {
	t.Helper()
	m := agentapi.MatchContext{MatchId: id, MatchToken: "token-" + id, Port: 23411, ContainerPort: e.ports[0],
		MaxDurationS: max(1, int(maxDuration/time.Second))}
	for _, p := range players {
		seat := mockagent.Seat(id, p)
		if p[0] == '!' {
			p, seat = p[1:], "forged"
		}
		m.Players = append(m.Players, agentapi.Player{PlayerId: p, Seat: seat})
	}
	m, err := e.agent.Allocate(m)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func confirmed(id string) func(mockagent.Observations) bool {
	return func(o mockagent.Observations) bool {
		for _, r := range o.Readies {
			if r.Body.MatchId != nil && *r.Body.MatchId == id {
				return true
			}
		}
		return false
	}
}

func ended(id string) func(mockagent.Observations) bool {
	return func(o mockagent.Observations) bool {
		for _, e := range o.Ended {
			if e.Body.MatchId == id {
				return true
			}
		}
		return false
	}
}

func lastPlayers(o mockagent.Observations, matchID string) int {
	n := -1
	for _, h := range o.Heartbeats {
		if p, ok := testkit.Players(h.Body, matchID); ok {
			n = p
		}
	}
	return n
}

// peer is a player's UDP socket.
type peer struct {
	t    *testing.T
	conn *net.UDPConn
}

func dial(t *testing.T, port int) *peer {
	t.Helper()
	c, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &peer{t: t, conn: c}
}

func (p *peer) send(m wire.Message) {
	if _, err := p.conn.Write(wire.Encode(m)); err != nil {
		p.t.Fatal(err)
	}
}

// recv returns the next message, or fails the test after within.
func (p *peer) recv(within time.Duration) wire.Message {
	p.t.Helper()
	buf := make([]byte, wire.MaxSize)
	_ = p.conn.SetReadDeadline(time.Now().Add(within))
	n, err := p.conn.Read(buf)
	if err != nil {
		p.t.Fatalf("no message: %v", err)
	}
	m, err := wire.Decode(buf[:n])
	if err != nil {
		p.t.Fatal(err)
	}
	return m
}

func (p *peer) join(m agentapi.MatchContext, player string) wire.Message {
	p.t.Helper()
	seat := ""
	for _, pl := range m.Players {
		if pl.PlayerId == player {
			seat = pl.Seat
		}
	}
	p.send(wire.Message{Type: wire.Join, MatchID: m.MatchId, PlayerID: player, Seat: seat})
	return p.recv(wait)
}

// TestSeatsAndEchoes: a good seat is admitted, counted and echoed; a bad one is refused with the agent's reason; a
// match whose last player leaves ends as completed, and the game takes the next match without restarting.
func TestSeatsAndEchoes(t *testing.T) {
	e := start(t, 1, mockagent.Config{})
	m := e.allocate(t, "m1", time.Minute, "good", "!bad")
	e.waitFor(t, "confirmed", confirmed("m1"))
	good, bad := dial(t, e.ports[0]), dial(t, e.ports[0])
	if r := good.join(m, "good"); r.Type != wire.Joined {
		t.Fatalf("good seat: %+v", r)
	}
	if r := bad.join(m, "bad"); r.Type != wire.Refused || r.Reason != "bad_signature" {
		t.Fatalf("bad seat: %+v", r)
	}
	bad.send(wire.Message{Type: wire.Echo, Data: "x"})
	if r := bad.recv(wait); r.Type != wire.Refused || r.Reason != wire.NotJoined {
		t.Errorf("a refused player's echo: %+v", r)
	}
	good.send(wire.Message{Type: wire.Echo, Data: "hello"})
	if r := good.recv(wait); r.Type != wire.Echo || r.Data != "hello" {
		t.Errorf("echo: %+v", r)
	}
	e.waitFor(t, "a heartbeat counting one player", func(o mockagent.Observations) bool { return lastPlayers(o, "m1") == 1 })
	good.send(wire.Message{Type: wire.Leave})
	e.waitFor(t, "match/ended", ended("m1"))
	o := e.agent.Observed()
	if len(o.Lefts) != 1 || o.Lefts[0].Body.PlayerId != "good" || *o.Lefts[0].Body.Reason != "quit" || o.Ended[0].Body.Reason != "completed" {
		t.Errorf("left %+v, ended %+v", o.Lefts, o.Ended)
	}
	m2 := e.allocate(t, "m2", time.Minute, "next")
	e.waitFor(t, "the next match confirmed", confirmed("m2"))
	if r := dial(t, e.ports[0]).join(m2, "next"); r.Type != wire.Joined {
		t.Errorf("next match: %+v", r)
	}
	if n := len(e.agent.Observed().Hellos); n != 1 {
		t.Errorf("%d hellos: the game restarted", n)
	}
}

// TestJoinBeforeTheMatch: a player who arrives before the game took the match is told no_match, and may try again.
func TestJoinBeforeTheMatch(t *testing.T) {
	e := start(t, 1, mockagent.Config{})
	p := dial(t, e.ports[0])
	early := agentapi.MatchContext{MatchId: "m1", Players: []agentapi.Player{{PlayerId: "a", Seat: mockagent.Seat("m1", "a")}}}
	if r := p.join(early, "a"); r.Type != wire.Refused || r.Reason != wire.NoMatch {
		t.Fatalf("before the match: %+v", r)
	}
	m := e.allocate(t, "m1", time.Minute, "a")
	e.waitFor(t, "confirmed", confirmed("m1"))
	if r := p.join(m, "a"); r.Type != wire.Joined {
		t.Errorf("after: %+v", r)
	}
}

// TestMatchEndsByMaxDuration: the contract's rule (plan P1.2 D15): with a player still in it, the match ends at
// maxDurationS after allocatedAt, and the player is told.
func TestMatchEndsByMaxDuration(t *testing.T) {
	e := start(t, 1, mockagent.Config{})
	m := e.allocate(t, "m1", time.Second, "a")
	e.waitFor(t, "confirmed", confirmed("m1"))
	p := dial(t, e.ports[0])
	if r := p.join(m, "a"); r.Type != wire.Joined {
		t.Fatalf("join: %+v", r)
	}
	if r := p.recv(wait); r.Type != wire.Ended {
		t.Errorf("got %+v, want ended", r)
	}
	e.waitFor(t, "match/ended", ended("m1"))
	o := e.agent.Observed()
	if took := o.Ended[0].At.Sub(m.AllocatedAt); o.Ended[0].Body.Reason != "max_duration" || took < time.Second || took > 2*time.Second {
		t.Errorf("ended %+v after %s", o.Ended[0].Body, took)
	}
}

// TestSilentPlayerLeaves: UDP has no hang-up, so a player silent for the idle limit has left.
func TestSilentPlayerLeaves(t *testing.T) {
	e := start(t, 1, mockagent.Config{})
	m := e.allocate(t, "m1", time.Minute, "a")
	e.waitFor(t, "confirmed", confirmed("m1"))
	if r := dial(t, e.ports[0]).join(m, "a"); r.Type != wire.Joined {
		t.Fatalf("join: %+v", r)
	}
	e.waitFor(t, "match/ended", ended("m1"))
	if l := e.agent.Observed().Lefts; len(l) != 1 || *l[0].Body.Reason != "disconnected" {
		t.Errorf("left %+v", l)
	}
}

// TestEveryPortTakesPlayers: with five ports, all belong to the match (one match per server), so a player may join
// on any.
func TestEveryPortTakesPlayers(t *testing.T) {
	e := start(t, 5, mockagent.Config{})
	m := e.allocate(t, "m1", time.Minute, "a", "b")
	e.waitFor(t, "confirmed", confirmed("m1"))
	for i, player := range []string{"a", "b"} {
		port := e.ports[len(e.ports)-1-i]
		p := dial(t, port)
		if r := p.join(m, player); r.Type != wire.Joined {
			t.Errorf("port %d: %+v", port, r)
		}
		p.send(wire.Message{Type: wire.Echo, Data: strconv.Itoa(port)})
		if r := p.recv(wait); r.Data != strconv.Itoa(port) {
			t.Errorf("port %d echoed %+v", port, r)
		}
	}
}

// TestExitAfterTheMatch: when the agent answers match/ended with exit (the build recycles servers), the game exits 0.
func TestExitAfterTheMatch(t *testing.T) {
	e := start(t, 1, mockagent.Config{Next: agentapi.Exit})
	e.allocate(t, "m1", time.Second)
	e.waitFor(t, "match/ended", ended("m1"))
	if c := e.exitCode(t); c != 0 {
		t.Errorf("exit code %d", c)
	}
}

// TestRestartFlag: the heartbeat's restart flag makes the game exit 0 between matches.
func TestRestartFlag(t *testing.T) {
	e := start(t, 1, mockagent.Config{})
	if err := e.agent.RequestRestart(false); err != nil {
		t.Fatal(err)
	}
	if c := e.exitCode(t); c != 0 {
		t.Errorf("exit code %d", c)
	}
}

// TestDrainTakesNoMatch: once the heartbeat says drain, the game takes no new match.
func TestDrainTakesNoMatch(t *testing.T) {
	e := start(t, 1, mockagent.Config{})
	if err := e.agent.SetDrain(true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * beat) // a heartbeat brings the flag
	e.allocate(t, "m1", time.Minute)
	time.Sleep(20 * beat)
	if confirmed("m1")(e.agent.Observed()) {
		t.Error("a draining game took a match")
	}
}
