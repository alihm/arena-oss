package testkit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/controlapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

const (
	beat  = 20 * time.Millisecond  // heartbeat interval and file poll in these tests
	match = 150 * time.Millisecond // a simulated match
	wait  = 5 * time.Second        // the longest any step may take
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// pair is a mock game running against a mock agent.
type pair struct {
	agent   *mockagent.Agent
	game    *mockgame.Game
	ports   []int
	control int
	exit    chan int
}

func start(t *testing.T, level int, mis mockgame.Misbehaviour, agentCfg mockagent.Config) *pair {
	t.Helper()
	dir := t.TempDir()
	agentCfg.DataDir, agentCfg.HeartbeatMs = dir, int(beat/time.Millisecond)
	a, err := mockagent.New(agentCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	p := &pair{agent: a, ports: []int{freePort(t), freePort(t)}, control: freePort(t), exit: make(chan int, 1)}
	p.game, err = mockgame.New(mockgame.Config{Level: level, Ports: p.ports, DataDir: dir, AgentURL: srv.URL,
		ControlPort: p.control, MatchDuration: match, Poll: beat, AllocationWait: 1, Misbehave: mis})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		code, err := p.game.Run(ctx)
		if err != nil && ctx.Err() == nil {
			t.Errorf("game: %v", err)
		}
		p.exit <- code
	}()
	return p
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	return c
}

func (p *pair) waitFor(t *testing.T, what string, cond func(mockagent.Observations) bool) {
	t.Helper()
	if err := p.agent.WaitFor(ctx(t), cond); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func (p *pair) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case c := <-p.exit:
		return c
	case <-time.After(wait):
		t.Fatal("the game did not exit")
		return -1
	}
}

func (p *pair) controlURL() string { return "http://127.0.0.1:" + strconv.Itoa(p.game.ControlPort()) }

func matchOf(id string, players ...string) agentapi.MatchContext {
	m := agentapi.MatchContext{MatchId: id, MatchToken: "token-" + id, Port: 23411, ContainerPort: 7001, MaxDurationS: 60}
	for _, pl := range players {
		seat := mockagent.Seat(id, pl)
		if pl[0] == '!' { // a player with a bad seat
			pl, seat = pl[1:], "forged"
		}
		m.Players = append(m.Players, agentapi.Player{PlayerId: pl, Seat: seat})
	}
	return m
}

func ready(o mockagent.Observations) bool {
	return len(o.Readies) > 0 && o.Readies[0].Body.MatchId == nil
}

// TestMocksLevel1 runs the mock game against the mock agent at level 1, the T08 done-when: hello, ready, heartbeats,
// an allocation through the long-poll and its confirmation, seat checks, match/ended with reset, a second match,
// and a clean exit when the agent asks for a restart.
func TestMocksLevel1(t *testing.T) {
	p := start(t, 1, mockgame.Misbehaviour{}, mockagent.Config{})
	p.waitFor(t, "hello and ready", func(o mockagent.Observations) bool { return o.Level == 1 && ready(o) })
	if err := mockagent.Probe(ctx(t), "127.0.0.1", p.ports, beat); err != nil {
		t.Fatal(err)
	}

	m, err := p.agent.Allocate(matchOf("m1", "p1", "!p2"))
	if err != nil {
		t.Fatal(err)
	}
	if took, err := p.agent.Confirmed(ctx(t), "m1", m.AllocatedAt); err != nil || took > time.Second {
		t.Fatalf("confirmation: %v after %v", err, took)
	}
	p.waitFor(t, "first match ended", func(o mockagent.Observations) bool { return len(o.Ended) == 1 })
	o := p.agent.Observed()
	if len(o.Joins) != 2 || !o.Joins[0].Body.Verdict.Ok || o.Joins[1].Body.Verdict.Ok {
		t.Errorf("joins: %+v", o.Joins)
	}
	inMatch := slices.IndexFunc(o.Heartbeats, func(h mockagent.Timed[agentapi.Heartbeat]) bool {
		_, ok := testkit.Players(h.Body, "m1")
		return ok
	})
	if n, _ := testkit.Players(o.Heartbeats[max(inMatch, 0)].Body, "m1"); inMatch < 0 || n != 1 {
		t.Errorf("no heartbeat during m1 with the one admitted player: %+v", o.Heartbeats)
	}
	if e := o.Ended[0].Body; e.MatchId != "m1" || e.Reason != "completed" || e.Results == nil {
		t.Errorf("match/ended: %+v", e)
	}

	if _, err := p.agent.Allocate(matchOf("m2", "p3")); err != nil {
		t.Fatal(err)
	}
	p.waitFor(t, "second match confirmed", func(o mockagent.Observations) bool { return len(o.Readies) == 3 })
	if err := p.agent.RequestRestart(false); err != nil {
		t.Fatal(err)
	}
	if code := p.exitCode(t); code != 0 {
		t.Fatalf("exit code %d after a restart request", code)
	}
	o = p.agent.Observed()
	if len(o.Ended) != 2 || o.Ended[1].Body.MatchId != "m2" || o.Ended[1].Body.Reason != "completed" {
		t.Errorf("the second match did not end before the exit: %+v", o.Ended)
	}
	if n := len(o.Heartbeats); n < 5 {
		t.Errorf("only %d heartbeats", n)
	}
}

// TestMocksLevel0 plays a level 0 match through the volume's files: match.json in, ended out, exit 0.
func TestMocksLevel0(t *testing.T) {
	p := start(t, 0, mockgame.Misbehaviour{}, mockagent.Config{})
	if err := mockagent.Probe(ctx(t), "127.0.0.1", p.ports, beat); err != nil {
		t.Fatal(err)
	}
	if _, err := p.agent.Allocate(matchOf("m1", "p1")); err != nil {
		t.Fatal(err)
	}
	if code := p.exitCode(t); code != 0 {
		t.Fatalf("exit code %d after a level 0 match", code)
	}
	ended, results, err := p.agent.Ended()
	if err != nil || !ended || results["winner"] != "p1" {
		t.Errorf("ended: %v %v %v", ended, results, err)
	}
	if o := p.agent.Observed(); len(o.Hellos) != 0 {
		t.Errorf("a level 0 game said hello: %+v", o.Hellos)
	}

	q := start(t, 0, mockgame.Misbehaviour{}, mockagent.Config{})
	if err := mockagent.Probe(ctx(t), "127.0.0.1", q.ports, beat); err != nil {
		t.Fatal(err)
	}
	if err := q.agent.RequestRestart(false); err != nil {
		t.Fatal(err)
	}
	if code := q.exitCode(t); code != 0 {
		t.Fatalf("exit code %d on the restart file", code)
	}
}

// TestMocksLevel2 drives the control API: the secret, health, rooms, kick, commands and drain.
func TestMocksLevel2(t *testing.T) {
	p := start(t, 2, mockgame.Misbehaviour{}, mockagent.Config{})
	p.waitFor(t, "hello", func(o mockagent.Observations) bool { return o.Level == 2 && ready(o) })
	if h := p.agent.Observed().Hellos[0].Body; h.ControlPort == nil || *h.ControlPort != p.control {
		t.Fatalf("hello's control port: %+v", h.ControlPort)
	}
	ctl, err := p.agent.Control(p.controlURL())
	if err != nil {
		t.Fatal(err)
	}
	anon, err := controlapi.NewClientWithResponses(p.controlURL() + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := anon.GetHealthWithResponse(ctx(t)); err != nil || r.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("health without the secret: %v %d", err, r.StatusCode())
	}
	if r, err := ctl.GetHealthWithResponse(ctx(t)); err != nil || r.JSON200 == nil || r.JSON200.Status != controlapi.Ok {
		t.Fatalf("health: %v %+v", err, r)
	}

	if _, err := p.agent.Allocate(matchOf("m1", "p1", "p2")); err != nil {
		t.Fatal(err)
	}
	p.waitFor(t, "confirmed", func(o mockagent.Observations) bool { return len(o.Joins) == 2 })
	rooms, err := ctl.ListRoomsWithResponse(ctx(t))
	if err != nil || rooms.JSON200 == nil || len(*rooms.JSON200) != 1 {
		t.Fatalf("rooms: %v %+v", err, rooms)
	}
	roomID := (*rooms.JSON200)[0].RoomId
	if r, err := ctl.KickPlayerWithResponse(ctx(t), roomID, controlapi.Kick{PlayerId: "p2"}); err != nil || r.StatusCode() != http.StatusNoContent {
		t.Fatalf("kick: %v %d", err, r.StatusCode())
	}
	if _, players, _ := p.game.Room(); !slices.Equal(players, []string{"p1"}) {
		t.Errorf("players after the kick: %v", players)
	}
	if r, err := ctl.KickPlayerWithResponse(ctx(t), "no-such-room", controlapi.Kick{PlayerId: "p1"}); err != nil || r.StatusCode() != http.StatusNotFound {
		t.Errorf("kick in a missing room: %v %d", err, r.StatusCode())
	}
	if r, err := ctl.RunCommandWithResponse(ctx(t), "echo", map[string]any{"item": "sword"}); err != nil || r.JSON200 == nil {
		t.Errorf("command: %v %+v", err, r)
	}
	if r, err := ctl.SnapshotRoomWithResponse(ctx(t), roomID); err != nil || r.StatusCode() != http.StatusNotImplemented {
		t.Errorf("a level 2 game served snapshot: %v %d", err, r.StatusCode())
	}
	reason := "moderation"
	if r, err := ctl.EndRoomWithResponse(ctx(t), roomID, controlapi.EndRoom{Reason: &reason}); err != nil || r.StatusCode() != http.StatusAccepted {
		t.Fatalf("end: %v %d", err, r.StatusCode())
	}
	p.waitFor(t, "ended by the control API", func(o mockagent.Observations) bool {
		return len(o.Ended) == 1 && o.Ended[0].Body.Reason == "moderation"
	})

	if r, err := ctl.DrainWithResponse(ctx(t), controlapi.Drain{DeadlineS: 1}); err != nil || r.StatusCode() != http.StatusAccepted {
		t.Fatalf("drain: %v %d", err, r.StatusCode())
	}
	if _, err := p.agent.Allocate(matchOf("m2", "p1")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * beat)
	if o := p.agent.Observed(); len(o.Readies) != 2 {
		t.Errorf("a draining game took a match: %+v", o.Readies)
	}
}

// TestMocksLevel3 restores one game's snapshot in a second game and gets an equal room (conformance item 7).
func TestMocksLevel3(t *testing.T) {
	snapshotOf := func(p *pair, ctl *controlapi.ClientWithResponses) []byte {
		t.Helper()
		id, _, ok := p.game.Room()
		if !ok {
			t.Fatal("no room")
		}
		r, err := ctl.SnapshotRoomWithResponse(ctx(t), id)
		if err != nil || r.StatusCode() != http.StatusOK {
			t.Fatalf("snapshot: %v %d", err, r.StatusCode())
		}
		return r.Body
	}
	for _, bad := range []bool{false, true} {
		src := start(t, 3, mockgame.Misbehaviour{BadSnapshot: bad}, mockagent.Config{})
		dst := start(t, 3, mockgame.Misbehaviour{}, mockagent.Config{})
		src.waitFor(t, "capacity", func(o mockagent.Observations) bool { return len(o.Capacity) == 1 && o.Level == 3 })
		dst.waitFor(t, "hello", func(o mockagent.Observations) bool { return o.Level == 3 })
		m, err := src.agent.Allocate(matchOf("m1", "p1", "p2"))
		if err != nil {
			t.Fatal(err)
		}
		src.waitFor(t, "joined", func(o mockagent.Observations) bool { return len(o.Joins) == 2 })
		srcCtl, _ := src.agent.Control(src.controlURL())
		dstCtl, _ := dst.agent.Control(dst.controlURL())
		state := snapshotOf(src, srcCtl)

		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		part, _ := w.CreateFormFile("state", "state")
		_, _ = part.Write(state)
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="match"`)
		h.Set("Content-Type", "application/json")
		part, _ = w.CreatePart(h)
		_ = json.NewEncoder(part).Encode(m)
		_ = w.Close()
		r, err := dstCtl.RestoreRoomWithBodyWithResponse(ctx(t), w.FormDataContentType(), &body)
		if err != nil || r.JSON200 == nil {
			t.Fatalf("restore: %v %+v", err, r)
		}
		_, srcPlayers, _ := src.game.Room()
		_, dstPlayers, _ := dst.game.Room()
		equal := slices.Equal(srcPlayers, dstPlayers) && bytes.Equal(snapshotOf(dst, dstCtl), snapshotOf(src, srcCtl))
		if equal == bad {
			t.Errorf("BadSnapshot=%v: restored room equal = %v", bad, equal)
		}
	}
}

// TestMisbehaviours checks that each scripted misbehaviour is visible to the agent, so the conformance suite can
// catch it.
func TestMisbehaviours(t *testing.T) {
	t.Run("NoHello", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{NoHello: true}, mockagent.Config{})
		if _, err := p.agent.Allocate(matchOf("m1", "p1")); err != nil {
			t.Fatal(err)
		}
		if code := p.exitCode(t); code != 0 || len(p.agent.Observed().Hellos) != 0 {
			t.Errorf("exit %d, hellos %d: want a level 0 game", code, len(p.agent.Observed().Hellos))
		}
	})
	t.Run("SkipHeartbeats", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{SkipHeartbeats: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		time.Sleep(10 * beat)
		if n := len(p.agent.Observed().Heartbeats); n != 0 {
			t.Errorf("%d heartbeats", n)
		}
	})
	t.Run("HeartbeatEvery", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{HeartbeatEvery: 5 * beat}, mockagent.Config{})
		p.waitFor(t, "two heartbeats", func(o mockagent.Observations) bool { return len(o.Heartbeats) >= 2 })
		hb := p.agent.Observed().Heartbeats
		if gap := hb[1].At.Sub(hb[0].At); gap < 3*beat {
			t.Errorf("heartbeat gap %v; want about %v", gap, 5*beat)
		}
	})
	t.Run("NoConfirm", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{NoConfirm: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		m, _ := p.agent.Allocate(matchOf("m1", "p1"))
		c, cancel := context.WithTimeout(context.Background(), 10*beat)
		defer cancel()
		if _, err := p.agent.Confirmed(c, "m1", m.AllocatedAt); err == nil {
			t.Error("confirmed")
		}
	})
	t.Run("ConfirmDelay", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{ConfirmDelay: 10 * beat}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		m, _ := p.agent.Allocate(matchOf("m1", "p1"))
		if took, err := p.agent.Confirmed(ctx(t), "m1", m.AllocatedAt); err != nil || took < 10*beat {
			t.Errorf("confirmed after %v (%v); want at least %v", took, err, 10*beat)
		}
	})
	t.Run("IgnoreJoinVerdict", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{IgnoreJoinVerdict: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		_, _ = p.agent.Allocate(matchOf("m1", "p1", "!p2"))
		p.waitFor(t, "joins", func(o mockagent.Observations) bool { return len(o.Joins) == 2 })
		p.waitFor(t, "a heartbeat with both players", func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.Heartbeats, func(h mockagent.Timed[agentapi.Heartbeat]) bool {
				n, _ := testkit.Players(h.Body, "m1")
				return n == 2
			})
		})
	})
	t.Run("NoReset", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{NoReset: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		_, _ = p.agent.Allocate(matchOf("m1", "p1"))
		if code := p.exitCode(t); code != 0 {
			t.Errorf("exit code %d", code)
		}
	})
	t.Run("OverclaimCapabilities", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{OverclaimCapabilities: true}, mockagent.Config{})
		p.waitFor(t, "hello", func(o mockagent.Observations) bool { return len(o.Hellos) == 1 })
		caps := *p.agent.Observed().Hellos[0].Body.Capabilities
		if !slices.Contains(caps, "snapshot") {
			t.Fatalf("capabilities %v", caps)
		}
		if conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(p.control), beat); err == nil {
			_ = conn.Close()
			t.Error("a level 1 game serves a control API")
		}
	})
	t.Run("NoAuth", func(t *testing.T) {
		p := start(t, 2, mockgame.Misbehaviour{NoAuth: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		anon, _ := controlapi.NewClientWithResponses(p.controlURL() + "/v1")
		if r, err := anon.GetHealthWithResponse(ctx(t)); err != nil || r.StatusCode() != http.StatusOK {
			t.Errorf("health without the secret: %v %d", err, r.StatusCode())
		}
	})
	t.Run("BadHealth", func(t *testing.T) {
		p := start(t, 2, mockgame.Misbehaviour{BadHealth: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		ctl, _ := p.agent.Control(p.controlURL())
		if r, err := ctl.GetHealthWithResponse(ctx(t)); err != nil || r.JSON200 == nil || r.JSON200.Status.Valid() {
			t.Errorf("health: %v %+v", err, r)
		}
	})
	t.Run("SlowControl", func(t *testing.T) {
		p := start(t, 2, mockgame.Misbehaviour{SlowControl: 10 * beat}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		ctl, _ := p.agent.Control(p.controlURL())
		began := time.Now()
		if _, err := ctl.GetHealthWithResponse(ctx(t)); err != nil || time.Since(began) < 10*beat {
			t.Errorf("health in %v (%v)", time.Since(began), err)
		}
	})
	t.Run("ControlOnGamePort", func(t *testing.T) {
		p := start(t, 2, mockgame.Misbehaviour{ControlOnGamePort: true}, mockagent.Config{})
		p.waitFor(t, "hello", func(o mockagent.Observations) bool { return len(o.Hellos) == 1 })
		if cp := p.agent.Observed().Hellos[0].Body.ControlPort; cp == nil || *cp != p.ports[0] {
			t.Errorf("control port %v; want the game port %d", cp, p.ports[0])
		}
	})
	t.Run("IgnoreDrain", func(t *testing.T) {
		p := start(t, 1, mockgame.Misbehaviour{IgnoreDrain: true}, mockagent.Config{})
		p.waitFor(t, "ready", ready)
		_ = p.agent.SetDrain(true)
		p.waitFor(t, "a heartbeat after the drain", func(o mockagent.Observations) bool { return len(o.Heartbeats) >= 3 })
		_, _ = p.agent.Allocate(matchOf("m1", "p1"))
		p.waitFor(t, "a match taken while draining", func(o mockagent.Observations) bool { return len(o.Readies) == 2 })
	})
	t.Run("NonZeroExit", func(t *testing.T) {
		p := start(t, 0, mockgame.Misbehaviour{NonZeroExit: true}, mockagent.Config{})
		_ = mockagent.Probe(ctx(t), "127.0.0.1", p.ports, beat)
		_, _ = p.agent.Allocate(matchOf("m1", "p1"))
		if code := p.exitCode(t); code != 1 {
			t.Errorf("exit code %d", code)
		}
	})
	t.Run("ListenLoopback", func(t *testing.T) {
		ip := outsideIP(t)
		good := start(t, 0, mockgame.Misbehaviour{}, mockagent.Config{})
		bad := start(t, 0, mockgame.Misbehaviour{ListenLoopback: true}, mockagent.Config{})
		_ = mockagent.Probe(ctx(t), "127.0.0.1", bad.ports, beat)
		if err := mockagent.Probe(ctx(t), ip, good.ports, beat); err != nil {
			t.Errorf("0.0.0.0 not reachable at %s: %v", ip, err)
		}
		c, cancel := context.WithTimeout(context.Background(), 5*beat)
		defer cancel()
		if err := mockagent.Probe(c, ip, bad.ports, beat); err == nil {
			t.Errorf("a loopback-only game answered at %s", ip)
		}
	})
}

// outsideIP returns an address of this machine that is not loopback, as another container would reach it.
func outsideIP(t *testing.T) string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	t.Skip("no address outside loopback")
	return ""
}

// TestLevels checks the level a declaration earns (Architecture › Handshake).
func TestLevels(t *testing.T) {
	for _, c := range []struct {
		declared int
		caps     []string
		want     int
	}{
		{0, nil, 0}, {1, nil, 1}, {2, nil, 1}, {2, testkit.Capabilities(2), 2},
		{3, testkit.Capabilities(2), 2}, {3, testkit.Capabilities(3), 3}, {1, testkit.Capabilities(3), 1},
		{2, slices.DeleteFunc(testkit.Capabilities(2), func(c string) bool { return c == "drain" }), 1},
	} {
		if got := testkit.Level(c.declared, c.caps); got != c.want {
			t.Errorf("Level(%d, %v) = %d, want %d", c.declared, c.caps, got, c.want)
		}
	}
}
