package testkit_test

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
	"github.com/runonflux/arena-oss/contract/testkit/mockclient"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// startJoins is a level 1 mock game whose players join over port's transport, against a mock agent.
func startJoins(t *testing.T, transport string, matchLength time.Duration, mis mockgame.Misbehaviour) (*pair, mockclient.Target) {
	t.Helper()
	dir := t.TempDir()
	a, err := mockagent.New(mockagent.Config{DataDir: dir, HeartbeatMs: int(beat / time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	port := freePort(t)
	p := &pair{agent: a, ports: []int{port}, exit: make(chan int, 1)}
	p.game, err = mockgame.New(mockgame.Config{Level: 1, Ports: p.ports, Transports: map[int]string{port: transport},
		Joins: mockgame.JoinsClients, DataDir: dir, AgentURL: srv.URL, MatchDuration: matchLength, Poll: beat,
		AllocationWait: 1, Misbehave: mis})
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
	p.waitFor(t, "ready", func(o mockagent.Observations) bool { return len(o.Readies) > 0 })
	return p, mockclient.Target{Transport: transport, Host: "127.0.0.1", Port: port, Pin: a.CertSHA256()}
}

// players returns the player count of the last heartbeat for matchID.
func lastPlayers(o mockagent.Observations, matchID string) int {
	n := -1
	for _, h := range o.Heartbeats {
		if p, ok := testkit.Players(h.Body, matchID); ok {
			n = p
		}
	}
	return n
}

// TestJoinsOverEveryTransport: over each protocol a game may use, a player with a good seat is admitted and counted,
// one with a bad seat is refused with the agent's reason, and the admitted player hears the match end.
func TestJoinsOverEveryTransport(t *testing.T) {
	for _, transport := range mockwire.Transports {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			p, target := startJoins(t, transport, time.Second, mockgame.Misbehaviour{})
			m, err := p.agent.Allocate(matchOf("m1", "good", "!bad"))
			if err != nil {
				t.Fatal(err)
			}
			c := ctx(t)
			s, reply, err := mockclient.Join(c, target, mockwire.Join{MatchID: m.MatchId, PlayerID: "good", Seat: m.Players[0].Seat})
			if err != nil || !reply.Ok {
				t.Fatalf("good seat: %+v, %v", reply, err)
			}
			defer s.Close()
			_, reply, err = mockclient.Join(c, target, mockwire.Join{MatchID: m.MatchId, PlayerID: "bad", Seat: m.Players[1].Seat})
			if err != nil || reply.Ok || reply.Reason != "bad_signature" {
				t.Fatalf("bad seat: %+v, %v", reply, err)
			}
			p.waitFor(t, "a heartbeat counting the admitted player", func(o mockagent.Observations) bool { return lastPlayers(o, m.MatchId) == 1 })
			if err := s.Wait(c); err != nil {
				t.Fatalf("the end of the match: %v", err)
			}
			p.waitFor(t, "match/ended", func(o mockagent.Observations) bool { return len(o.Ended) == 1 })
		})
	}
}

// TestJoinBeforeTheMatch: a client that connects before the game took the match is told no_match, and
// mockclient.Join retries until the match is there.
func TestJoinBeforeTheMatch(t *testing.T) {
	p, target := startJoins(t, mockwire.TCP, time.Second, mockgame.Misbehaviour{})
	m := matchOf("m1", "good")
	done := make(chan mockwire.Reply, 1)
	go func() {
		_, reply, _ := mockclient.Join(ctx(t), target, mockwire.Join{MatchID: m.MatchId, PlayerID: "good", Seat: m.Players[0].Seat})
		done <- reply
	}()
	time.Sleep(5 * beat)
	if _, err := p.agent.Allocate(m); err != nil {
		t.Fatal(err)
	}
	if r := <-done; !r.Ok {
		t.Errorf("reply %+v", r)
	}
}

// TestLeavingPlayerIsNotCounted: a player who hangs up during the match is no longer counted.
func TestLeavingPlayerIsNotCounted(t *testing.T) {
	p, target := startJoins(t, mockwire.WebSocket, 10*time.Second, mockgame.Misbehaviour{})
	m, _ := p.agent.Allocate(matchOf("m1", "good"))
	s, reply, err := mockclient.Join(ctx(t), target, mockwire.Join{MatchID: m.MatchId, PlayerID: "good", Seat: m.Players[0].Seat})
	if err != nil || !reply.Ok {
		t.Fatalf("%+v, %v", reply, err)
	}
	p.waitFor(t, "one player", func(o mockagent.Observations) bool { return lastPlayers(o, m.MatchId) == 1 })
	s.Close()
	p.waitFor(t, "no player", func(o mockagent.Observations) bool { return lastPlayers(o, m.MatchId) == 0 })
}

// TestIgnoreJoinVerdictOverClients: the misbehaviour keeps a refused client (conformance item 4).
func TestIgnoreJoinVerdictOverClients(t *testing.T) {
	p, target := startJoins(t, mockwire.QUIC, 10*time.Second, mockgame.Misbehaviour{IgnoreJoinVerdict: true})
	m, _ := p.agent.Allocate(matchOf("m1", "!bad"))
	s, reply, err := mockclient.Join(ctx(t), target, mockwire.Join{MatchID: m.MatchId, PlayerID: "bad", Seat: m.Players[0].Seat})
	if err != nil || !reply.Ok {
		t.Fatalf("%+v, %v", reply, err)
	}
	defer s.Close()
	p.waitFor(t, "the refused player counted", func(o mockagent.Observations) bool { return lastPlayers(o, m.MatchId) == 1 })
}

// TestMatchEndsByMaxDuration: a match ends by its maxDurationS after allocatedAt (contract 1.0, plan P1.2 D15), and
// IgnoreMaxDuration plays past it (conformance item 8).
func TestMatchEndsByMaxDuration(t *testing.T) {
	for name, c := range map[string]struct {
		mis     mockgame.Misbehaviour
		atLeast time.Duration
		atMost  time.Duration
	}{
		"on time":           {mockgame.Misbehaviour{}, time.Second, 2 * time.Second},
		"IgnoreMaxDuration": {mockgame.Misbehaviour{IgnoreMaxDuration: true}, 3 * time.Second, 4 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, _ := startJoins(t, mockwire.TCP, 3*time.Second, c.mis)
			m := matchOf("m1")
			m.MaxDurationS = 1
			m, _ = p.agent.Allocate(m)
			var ended time.Time
			if err := p.agent.WaitFor(context.Background(), func(o mockagent.Observations) bool {
				i := slices.IndexFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == m.MatchId })
				if i >= 0 {
					ended = o.Ended[i].At
				}
				return i >= 0
			}); err != nil {
				t.Fatal(err)
			}
			if d := ended.Sub(m.AllocatedAt); d < c.atLeast || d > c.atMost {
				t.Errorf("ended %s after the allocation; want %s to %s", d, c.atLeast, c.atMost)
			}
		})
	}
}
