// Command echo-game is FluxArena's example game server (arena plan P1.2 T07) and the console's sample server. It
// implements Arena Contract level 1 with the generated Go client (contract/agentapi), in one file a studio can read
// from top to bottom:
//
//  1. listen on the game's UDP ports, 7001 to 7005, on every interface;
//  2. say hello to the agent at AGENT_URL, then send heartbeats and report ready;
//  3. wait for a match (a long-poll), confirm it, and admit each player who joins with a seat the agent accepts;
//  4. echo every datagram an admitted player sends;
//  5. end the match when every player has left, or at maxDurationS, report it, and do what the agent answers: take the
//     next match, or exit with code 0.
//
// Players speak the echo game's own protocol (package wire, README.md); client/ is its test client.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/examples/echo-game/wire"
)

// The game's fixed settings. Its container ports are part of the image, as any game's are: a build declares those it
// uses (Architecture › Build settings), fleet maps each to a public port, and players learn the public one from their
// assignment. One match runs at a time, on all the build's ports.
const (
	contractVersion = "1.0"
	firstPort       = 7001
	portCount       = 5                // 7001-7005, the most a build declares
	allocationWait  = 30               // seconds per long-poll, as in the contract's examples
	idleAfter       = 10 * time.Second // a player silent this long has left: UDP has no hang-up
	retryEvery      = time.Second      // while the agent is not reachable yet
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var ports []int
	for p := firstPort; p < firstPort+portCount; p++ {
		ports = append(ports, p)
	}
	code, err := run(ctx, config{AgentURL: os.Getenv("AGENT_URL"), Ports: ports, Log: log})
	stop()
	if err != nil {
		log.Error("echo-game stopped", "err", err)
	}
	os.Exit(code)
}

// config is what main sets; tests set other ports and shorter times.
type config struct {
	AgentURL       string
	Ports          []int
	Log            *slog.Logger
	IdleAfter      time.Duration
	AllocationWait int
	RetryEvery     time.Duration
}

type game struct {
	cfg   config
	agent *agentapi.ClientWithResponses
	conns []*net.UDPConn

	mu       sync.Mutex
	match    *agentapi.MatchContext // the match being played, nil between matches
	players  map[string]*player     // the match's admitted players, by address
	checking map[string]bool        // addresses whose seat the agent is checking
	everyone chan struct{}          // closed when the last admitted player has left
	emptied  bool                   // everyone is closed, or about to be
	draining bool                   // the agent's heartbeat flags
	restart  bool
}

type player struct {
	id   string
	conn *net.UDPConn
	addr *net.UDPAddr
	seen time.Time
}

// run plays matches until the agent says to stop; it returns the exit code.
func run(ctx context.Context, cfg config) (int, error) {
	if cfg.AgentURL == "" {
		return 1, errors.New("AGENT_URL is not set: the game runs beside the agent, whose address fleet sets there")
	}
	if cfg.IdleAfter == 0 {
		cfg.IdleAfter = idleAfter
	}
	if cfg.AllocationWait == 0 {
		cfg.AllocationWait = allocationWait
	}
	if cfg.RetryEvery == 0 {
		cfg.RetryEvery = retryEvery
	}
	agent, err := agentapi.NewClientWithResponses(strings.TrimSuffix(cfg.AgentURL, "/") + "/v1")
	if err != nil {
		return 1, err
	}
	g := &game{cfg: cfg, agent: agent}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 1. Listen on every interface (0.0.0.0), never 127.0.0.1: the agent and the players come from outside.
	for _, port := range cfg.Ports {
		conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		if err != nil {
			return 1, err
		}
		defer func() { _ = conn.Close() }()
		g.conns = append(g.conns, conn)
		go g.serve(ctx, conn)
	}
	go g.sweep(ctx)

	// 2. Hello, heartbeats, ready.
	reply, err := g.hello(ctx)
	if err != nil {
		return 1, err
	}
	go g.heartbeats(ctx, time.Duration(reply.HeartbeatMs)*time.Millisecond)
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{}); err != nil {
		return 1, err
	}
	cfg.Log.Info("ready", "ports", cfg.Ports, "level", reply.Level)

	// 3-5. One match after another.
	for {
		g.mu.Lock()
		restart, draining := g.restart, g.draining
		g.mu.Unlock()
		switch {
		case restart:
			return 0, nil
		case draining: // take no more matches; the agent restarts or stops the game
			if err := sleep(ctx, cfg.RetryEvery); err != nil {
				return 0, nil
			}
			continue
		}
		wait := cfg.AllocationWait
		resp, err := g.agent.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil
			}
			return 1, err
		}
		g.mu.Lock()
		draining = g.draining
		g.mu.Unlock()
		if resp.JSON200 == nil || draining { // no match, or one sent as the drain began: a draining game takes none
			continue
		}
		next, err := g.play(ctx, *resp.JSON200)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil
			}
			return 1, err
		}
		if next != agentapi.Reset { // exit or restart: exit 0, and FluxOS starts the game again
			cfg.Log.Info("exiting after the match", "next", next)
			return 0, nil
		}
	}
}

// hello declares level 1 with no capabilities; it waits for the agent, which may start after the game.
func (g *game) hello(ctx context.Context) (*agentapi.HelloReply, error) {
	sdk := "echo-game/" + contractVersion
	h := agentapi.Hello{Contract: contractVersion, Level: 1, Sdk: &sdk}
	for {
		resp, err := g.agent.HelloWithResponse(ctx, h)
		switch {
		case err == nil && resp.JSON200 != nil:
			return resp.JSON200, nil
		case err == nil && resp.StatusCode() == http.StatusConflict:
			return nil, errors.New("the agent does not take contract 1.x, and this game has no level 0 mode")
		case err == nil:
			return nil, fmt.Errorf("hello: %s", resp.Status())
		}
		g.cfg.Log.Debug("the agent is not reachable yet", "err", err)
		if err := sleep(ctx, g.cfg.RetryEvery); err != nil {
			return nil, err
		}
	}
}

// heartbeats reports the match and its player count every interval, and keeps the agent's drain and restart flags.
func (g *game) heartbeats(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		hb := agentapi.Heartbeat{Matches: []agentapi.MatchLoad{}} // the contract requires the list, even empty
		if g.match != nil {
			hb.Matches = append(hb.Matches, agentapi.MatchLoad{MatchId: g.match.MatchId, Players: len(g.players)})
		}
		g.mu.Unlock()
		resp, err := g.agent.HeartbeatWithResponse(ctx, hb)
		if err != nil || resp.JSON200 == nil {
			g.cfg.Log.Warn("heartbeat", "err", err)
			continue
		}
		g.mu.Lock()
		g.draining = g.draining || resp.JSON200.Drain
		g.restart = g.restart || resp.JSON200.Restart // acted on between matches
		g.mu.Unlock()
	}
}

// play runs one match and returns what the agent says to do next.
func (g *game) play(ctx context.Context, m agentapi.MatchContext) (agentapi.MatchEndedReplyNext, error) {
	everyone := make(chan struct{})
	g.mu.Lock()
	g.match, g.players, g.checking, g.everyone, g.emptied = &m, map[string]*player{}, map[string]bool{}, everyone, false
	g.mu.Unlock()
	id := m.MatchId
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{MatchId: &id}); err != nil {
		return "", err
	}
	g.cfg.Log.Info("match", "id", m.MatchId, "players", len(m.Players), "publicPort", m.Port)

	// The contract's rule: a match ends no later than maxDurationS after allocatedAt.
	deadline := time.NewTimer(time.Until(m.AllocatedAt.Add(time.Duration(m.MaxDurationS) * time.Second)))
	defer deadline.Stop()
	reason := "completed"
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-everyone:
	case <-deadline.C:
		reason = "max_duration"
	}

	g.mu.Lock()
	admitted := len(g.players)
	for _, p := range g.players {
		p.send(wire.Message{Type: wire.Ended, MatchID: m.MatchId})
	}
	g.match, g.players, g.checking = nil, nil, nil
	g.mu.Unlock()
	durationS := int(time.Since(m.AllocatedAt).Seconds())
	results := map[string]any{"playersAtEnd": admitted}
	resp, err := g.agent.MatchEndedWithResponse(ctx, agentapi.MatchEnded{MatchId: m.MatchId, Reason: reason, DurationS: &durationS, Results: &results})
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		return "", fmt.Errorf("match/ended: %s", resp.Status())
	}
	g.cfg.Log.Info("match ended", "id", m.MatchId, "reason", reason, "next", resp.JSON200.Next)
	return resp.JSON200.Next, nil
}

// serve reads one port's datagrams.
func (g *game) serve(ctx context.Context, conn *net.UDPConn) {
	buf := make([]byte, wire.MaxSize)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			return // the port closed: the game is stopping
		}
		msg, err := wire.Decode(buf[:n])
		if err != nil {
			continue // not ours
		}
		switch msg.Type {
		case wire.Join:
			go g.join(ctx, conn, addr, msg)
		case wire.Echo:
			g.echo(conn, addr, msg)
		case wire.Leave:
			g.leave(ctx, addr.String(), "quit")
		}
	}
}

// join asks the agent whether the player's seat is good, and admits or refuses the player.
func (g *game) join(ctx context.Context, conn *net.UDPConn, addr *net.UDPAddr, msg wire.Message) {
	reply := func(m wire.Message) { _, _ = conn.WriteToUDP(wire.Encode(m), addr) }
	key := addr.String()
	g.mu.Lock()
	switch {
	case g.match == nil || g.match.MatchId != msg.MatchID:
		g.mu.Unlock()
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: wire.NoMatch})
		return
	case g.players[key] != nil: // a join resent before our answer arrived
		g.mu.Unlock()
		reply(wire.Message{Type: wire.Joined, MatchID: msg.MatchID})
		return
	case g.checking[key]:
		g.mu.Unlock()
		return
	}
	g.checking[key] = true
	g.mu.Unlock()

	resp, err := g.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: msg.MatchID, PlayerId: msg.PlayerID, Seat: msg.Seat})
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.match == nil || g.match.MatchId != msg.MatchID { // the match ended meanwhile
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: wire.NoMatch})
		return
	}
	delete(g.checking, key)
	switch {
	case err != nil || resp.JSON200 == nil:
		g.cfg.Log.Warn("players/joined", "err", err)
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: "agent_unavailable"})
	case !resp.JSON200.Ok:
		reason := "refused"
		if resp.JSON200.Reason != nil {
			reason = *resp.JSON200.Reason
		}
		g.cfg.Log.Info("player refused", "player", msg.PlayerID, "reason", reason)
		reply(wire.Message{Type: wire.Refused, MatchID: msg.MatchID, Reason: reason})
	default:
		g.players[key] = &player{id: msg.PlayerID, conn: conn, addr: addr, seen: time.Now()}
		g.cfg.Log.Info("player joined", "player", msg.PlayerID)
		reply(wire.Message{Type: wire.Joined, MatchID: msg.MatchID})
	}
}

// echo sends an admitted player's message back to it.
func (g *game) echo(conn *net.UDPConn, addr *net.UDPAddr, msg wire.Message) {
	g.mu.Lock()
	p := g.players[addr.String()]
	if p != nil {
		p.seen = time.Now()
	}
	g.mu.Unlock()
	if p == nil {
		_, _ = conn.WriteToUDP(wire.Encode(wire.Message{Type: wire.Refused, Reason: wire.NotJoined}), addr)
		return
	}
	p.send(msg)
}

// leave removes a player, tells the agent why, and ends the match when nobody is left.
func (g *game) leave(ctx context.Context, key, why string) {
	g.mu.Lock()
	p := g.players[key]
	if p == nil {
		g.mu.Unlock()
		return
	}
	delete(g.players, key)
	matchID, everyone := g.match.MatchId, g.everyone
	last := len(g.players) == 0 && !g.emptied
	g.emptied = g.emptied || last
	g.mu.Unlock()
	g.cfg.Log.Info("player left", "player", p.id, "why", why)
	if _, err := g.agent.PlayerLeftWithResponse(ctx, agentapi.PlayerLeft{MatchId: matchID, PlayerId: p.id, Reason: &why}); err != nil {
		g.cfg.Log.Warn("players/left", "err", err)
	}
	if last { // only after players/left, so the agent hears the player leave before the match ends
		close(everyone)
	}
}

// sweep counts a player silent for IdleAfter as gone.
func (g *game) sweep(ctx context.Context) {
	t := time.NewTicker(g.cfg.IdleAfter / 4)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var gone []string
		g.mu.Lock()
		for key, p := range g.players {
			if time.Since(p.seen) > g.cfg.IdleAfter {
				gone = append(gone, key)
			}
		}
		g.mu.Unlock()
		for _, key := range gone {
			g.leave(ctx, key, "disconnected")
		}
	}
}

func (p *player) send(m wire.Message) { _, _ = p.conn.WriteToUDP(wire.Encode(m), p.addr) }

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
