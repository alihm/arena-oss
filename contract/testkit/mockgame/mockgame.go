// Package mockgame is a game server for testing agents and the conformance suite (arena plan P1.0 T08). It
// implements contract levels 0–3: level 0 through the shared volume's files, level 1 through the agent API
// (contract/agentapi), levels 2 and 3 by serving the control API (contract/controlapi). Each match is simulated: the
// players in the match context join with their seats, the match lasts Config.MatchDuration unless ended earlier, and
// it ends with results. Misbehaviour makes it break the contract on purpose, one rule at a time, so each conformance
// check can be shown to fail.
package mockgame

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// Misbehaviour breaks one contract rule each; the conformance item it breaks is in brackets (FluxArena Architecture ›
// Conformance and certification).
type Misbehaviour struct {
	ListenLoopback        bool          // game ports on 127.0.0.1, not 0.0.0.0 [1, 9]
	ControlOnGamePort     bool          // the control API on the first game port, reachable from outside [1]
	NoHello               bool          // a level 1+ game that never says hello: it runs as level 0
	OverclaimCapabilities bool          // declares `snapshot` and `spectate` without serving them [2]
	SkipHeartbeats        bool          // sends no heartbeats [3]
	HeartbeatEvery        time.Duration // heartbeats at this interval instead of the agent's [3]
	NoConfirm             bool          // never confirms an allocation [3]
	ConfirmDelay          time.Duration // confirms an allocation this late [3]
	IgnoreJoinVerdict     bool          // keeps a player the agent refused [4]
	NoAuth                bool          // control API answers without the slot secret [5]
	BadHealth             bool          // `health` answers with a status outside the schema [5]
	SlowControl           time.Duration // every control API answer comes this late [5]
	IgnoreDrain           bool          // takes matches after `drain` and does not end by the deadline [6]
	BadSnapshot           bool          // a snapshot restores to a different room [7]
	NoReset               bool          // exits after a match although told to reset [8]
	IgnoreMaxDuration     bool          // plays MatchDuration, past the match's maxDurationS [8]
	NonZeroExit           bool          // a level 0 game exits with code 1 after its match [9]
}

// Config configures the mock game. Zero values take the defaults named on each field.
type Config struct {
	// Level is the contract level the game implements, 0 to 3.
	Level int
	// Ports are the container ports it listens on (default 7001).
	Ports []int
	// Transports names each port's transport (mockwire): Echo, TCP and UDP echo without joins, by default.
	Transports map[int]string
	// Joins is how players join: "simulated" (default), the players in the match context join with their seats
	// at once, or "clients", players join by connecting to a port with mockwire.
	Joins string
	// Host is the address it listens on (default 0.0.0.0).
	Host string
	// DataDir is its volume (default /data); the agent writes .arena/ there.
	DataDir string
	// AgentURL is the agent API's address (default: AGENT_URL, else http://fluxagent_<FLUX_APP_NAME>:7070).
	AgentURL string
	// ControlPort is the control API's port at level 2+ (default 7071).
	ControlPort int
	// Secret is the slot secret (default: SLOT_SECRET, else the contents of DataDir/.arena/secret).
	Secret string
	// MatchDuration is how long a match lasts unless ended earlier or its maxDurationS comes first (default 10 s).
	MatchDuration time.Duration
	// Poll is how often a level 0 game reads its files (default 1 s, Architecture › Shared volume layout).
	Poll time.Duration
	// AllocationWait is the long-poll wait in seconds (default 30).
	AllocationWait int
	// Misbehave breaks contract rules on purpose.
	Misbehave Misbehaviour
	// Log receives the game's own log (default: discarded).
	Log *slog.Logger
}

func (c *Config) defaults() {
	if len(c.Ports) == 0 {
		c.Ports = []int{7001}
	}
	if c.Host == "" {
		c.Host = "0.0.0.0"
	}
	if c.Joins == "" {
		c.Joins = JoinsSimulated
	}
	if c.Misbehave.ListenLoopback {
		c.Host = "127.0.0.1"
	}
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if c.AgentURL == "" {
		c.AgentURL = os.Getenv("AGENT_URL")
	}
	if c.AgentURL == "" {
		c.AgentURL = "http://fluxagent_" + os.Getenv("FLUX_APP_NAME") + ":7070"
	}
	if c.ControlPort == 0 {
		c.ControlPort = 7071
	}
	if c.Secret == "" {
		c.Secret = os.Getenv("SLOT_SECRET")
	}
	if c.MatchDuration == 0 {
		c.MatchDuration = 10 * time.Second
	}
	if c.Poll == 0 {
		c.Poll = time.Second
	}
	if c.AllocationWait == 0 {
		c.AllocationWait = 30
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// How players join (Config.Joins).
const (
	JoinsSimulated = "simulated"
	JoinsClients   = "clients"
)

// room is the match the game is playing.
type room struct {
	ID      string
	Match   agentapi.MatchContext
	Players []string // players in the room, sorted
	Paused  bool
	done    chan struct{} // closed when the match ends
}

// Game is a mock game server. Create it with New and run it with Run.
type Game struct {
	cfg      Config
	agent    *agentapi.ClientWithResponses
	listener []io.Closer
	control  *http.Server

	mu           sync.Mutex
	room         *room
	endRoom      chan string // receives a reason to end the current match early
	draining     bool
	restartAfter bool
	restartNow   chan struct{}
	stopped      bool
	broadcasts   []string
	logLevel     string
	configVer    string
	caps         []string
}

// New returns a mock game with cfg's defaults filled in.
func New(cfg Config) (*Game, error) {
	cfg.defaults()
	if cfg.Level < 0 || cfg.Level > 3 {
		return nil, fmt.Errorf("mockgame: level %d is not 0 to 3", cfg.Level)
	}
	if cfg.Joins != JoinsSimulated && cfg.Joins != JoinsClients {
		return nil, fmt.Errorf("mockgame: joins %q is not %s or %s", cfg.Joins, JoinsSimulated, JoinsClients)
	}
	for p, t := range cfg.Transports {
		if !mockwire.Valid(t) || !slices.Contains(cfg.Ports, p) {
			return nil, fmt.Errorf("mockgame: transport %q for port %d", t, p)
		}
	}
	agent, err := agentapi.NewClientWithResponses(strings.TrimSuffix(cfg.AgentURL, "/") + "/v1")
	if err != nil {
		return nil, err
	}
	g := &Game{cfg: cfg, agent: agent, endRoom: make(chan string, 1), restartNow: make(chan struct{})}
	g.caps = testkit.Capabilities(cfg.Level)
	if cfg.Level == 1 && cfg.Misbehave.OverclaimCapabilities {
		g.caps = []string{"snapshot", "spectate"}
	}
	return g, nil
}

// Capabilities are the capabilities the game declares in hello.
func (g *Game) Capabilities() []string { return slices.Clone(g.caps) }

// ControlPort is the port its control API listens on (the first game port with ControlOnGamePort).
func (g *Game) ControlPort() int {
	if g.cfg.Misbehave.ControlOnGamePort {
		return g.cfg.Ports[0]
	}
	return g.cfg.ControlPort
}

// Run starts the game and returns its exit code: 0 for a clean exit (after a match, on `restart`, or when the agent
// says `exit` or `restart`), 1 for NonZeroExit. It returns early with ctx's error.
func (g *Game) Run(ctx context.Context) (int, error) {
	if err := g.listen(); err != nil {
		return 1, err
	}
	defer g.close()
	if g.cfg.Level >= 2 {
		if err := g.serveControl(); err != nil {
			return 1, err
		}
	}
	if g.cfg.Level == 0 || g.cfg.Misbehave.NoHello {
		return g.runLevel0(ctx)
	}
	return g.runIntegrated(ctx)
}

// listen opens every game port on Host: its transport (Config.Transports), else TCP and UDP echo.
func (g *Game) listen() error {
	for i, p := range g.cfg.Ports {
		addr := net.JoinHostPort(g.cfg.Host, strconv.Itoa(p))
		if t := g.cfg.Transports[p]; t != "" && t != mockwire.Echo {
			if err := g.serveTransport(t, addr); err != nil {
				return err
			}
			continue
		}
		if i == 0 && g.cfg.Misbehave.ControlOnGamePort && g.cfg.Level >= 2 {
			// The control API takes this TCP port (serveControl); UDP still echoes.
		} else {
			tl, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			g.listener = append(g.listener, tl)
			go func() {
				for {
					c, err := tl.Accept()
					if err != nil {
						return
					}
					go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
				}
			}()
		}
		ul, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		g.listener = append(g.listener, ul)
		go func() {
			buf := make([]byte, 1500)
			for {
				n, from, err := ul.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = ul.WriteTo(buf[:n], from)
			}
		}()
	}
	return nil
}

func (g *Game) close() {
	for _, l := range g.listener {
		_ = l.Close()
	}
	if g.control != nil {
		_ = g.control.Close()
	}
}

func (g *Game) arena(name string) string { return filepath.Join(g.cfg.DataDir, ".arena", name) }

func (g *Game) exitCode() int {
	if g.cfg.Misbehave.NonZeroExit {
		return 1
	}
	return 0
}

// runLevel0 plays one match from match.json, writes `ended` and exits; `restart` exits at once between matches, or
// after the match (at once with "now"); `drain` stops it taking a match.
func (g *Game) runLevel0(ctx context.Context) (int, error) {
	t := time.NewTicker(g.cfg.Poll)
	defer t.Stop()
	for {
		if _, err := os.Stat(g.arena("restart")); err == nil {
			return 0, nil
		}
		_, drainErr := os.Stat(g.arena("drain"))
		draining := drainErr == nil && !g.cfg.Misbehave.IgnoreDrain
		if b, err := os.ReadFile(g.arena("match.json")); err == nil && !draining {
			var m agentapi.MatchContext
			if err := json.Unmarshal(b, &m); err != nil {
				return 1, fmt.Errorf("mockgame: match.json: %w", err)
			}
			g.start(m)
			reason := g.play(ctx, m, true)
			g.finish()
			results, _ := json.Marshal(map[string]any{"winner": firstPlayer(m), "reason": reason})
			if err := os.WriteFile(g.arena("ended"), results, 0o644); err != nil {
				return 1, err
			}
			return g.exitCode(), nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-t.C:
		}
	}
}

func firstPlayer(m agentapi.MatchContext) string {
	if len(m.Players) == 0 {
		return ""
	}
	return m.Players[0].PlayerId
}

// runIntegrated is levels 1–3: hello, ready, heartbeats, and matches from the allocation long-poll.
func (g *Game) runIntegrated(ctx context.Context) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reply, err := g.hello(ctx)
	if err != nil {
		return 1, err
	}
	if reply == nil { // 409: the agent runs us as level 0
		return g.runLevel0(ctx)
	}
	if !g.cfg.Misbehave.SkipHeartbeats {
		every := time.Duration(reply.HeartbeatMs) * time.Millisecond
		if g.cfg.Misbehave.HeartbeatEvery > 0 {
			every = g.cfg.Misbehave.HeartbeatEvery
		}
		go g.heartbeats(ctx, every)
	}
	if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{}); err != nil {
		return 1, err
	}
	if g.cfg.Level == 3 {
		if _, err := g.agent.PostCapacityWithResponse(ctx, agentapi.Capacity{RoomsFree: 1, RoomsMax: 1}); err != nil {
			return 1, err
		}
	}
	for {
		if g.shouldExit() {
			return 0, nil
		}
		if g.isDraining() {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-g.restartNow:
				return 0, nil
			case <-time.After(g.cfg.Poll):
			}
			continue
		}
		wait := g.cfg.AllocationWait
		resp, err := g.agent.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 1, err
		}
		if resp.JSON200 == nil || g.isDraining() { // a draining game takes no new match, even one already sent
			continue
		}
		next, err := g.match(ctx, *resp.JSON200)
		if err != nil {
			return 1, err
		}
		if next != agentapi.Reset || g.cfg.Misbehave.NoReset || g.shouldExit() {
			return 0, nil
		}
	}
}

// hello declares the game; it returns nil after a 409.
func (g *Game) hello(ctx context.Context) (*agentapi.HelloReply, error) {
	h := agentapi.Hello{Contract: testkit.Contract, Level: g.cfg.Level}
	if len(g.caps) > 0 { // the schema has no null list: a game without capabilities leaves the field out
		h.Capabilities = &g.caps
	}
	sdk := "mockgame/" + testkit.Contract
	h.Sdk = &sdk
	if g.cfg.Level >= 2 {
		port := g.ControlPort()
		h.ControlPort = &port
		h.Commands = &[]agentapi.Command{{Name: "echo", Schema: map[string]any{"type": "object"}}}
		maxRooms := 1
		h.Rooms = &struct {
			Max *int `json:"max,omitempty"`
		}{Max: &maxRooms}
	}
	for {
		resp, err := g.agent.HelloWithResponse(ctx, h)
		switch {
		case err == nil && resp.JSON200 != nil:
			return resp.JSON200, nil
		case err == nil && resp.StatusCode() == http.StatusConflict:
			return nil, nil
		case err == nil:
			return nil, fmt.Errorf("mockgame: hello: %s", resp.Status())
		}
		g.cfg.Log.Debug("agent not reachable yet", "err", err)
		select { // the agent may start after the game
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(g.cfg.Poll):
		}
	}
}

func (g *Game) heartbeats(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		hb := testkit.Beat()
		if g.room != nil {
			hb = testkit.Beat(agentapi.MatchLoad{MatchId: g.room.Match.MatchId, Players: len(g.room.Players)})
		}
		g.mu.Unlock()
		resp, err := g.agent.HeartbeatWithResponse(ctx, hb)
		if err != nil || resp.JSON200 == nil {
			continue
		}
		g.mu.Lock()
		if resp.JSON200.Drain && !g.cfg.Misbehave.IgnoreDrain {
			g.draining = true
		}
		if resp.JSON200.Restart {
			g.restartAfter = true
		}
		g.mu.Unlock()
	}
}

func (g *Game) shouldExit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.restartAfter && g.room == nil
}

func (g *Game) isDraining() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.draining
}

// match confirms m, admits its players, plays it and reports its end; it returns the agent's `next`.
func (g *Game) match(ctx context.Context, m agentapi.MatchContext) (agentapi.MatchEndedReplyNext, error) {
	g.start(m)
	if !g.cfg.Misbehave.NoConfirm {
		if d := g.cfg.Misbehave.ConfirmDelay; d > 0 {
			time.Sleep(d)
		}
		id := m.MatchId
		if _, err := g.agent.ReadyWithResponse(ctx, agentapi.Ready{MatchId: &id}); err != nil {
			return "", err
		}
	}
	for _, p := range m.Players {
		if g.cfg.Joins == JoinsClients {
			break // players join by connecting (players.go)
		}
		resp, err := g.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: m.MatchId, PlayerId: p.PlayerId, Seat: p.Seat})
		if err != nil {
			return "", err
		}
		if resp.JSON200 != nil && (resp.JSON200.Ok || g.cfg.Misbehave.IgnoreJoinVerdict) {
			continue
		}
		// A refused player leaves the room at once; the others stay as they are, so a kick that came meanwhile holds.
		g.mu.Lock()
		if g.room != nil && g.room.Match.MatchId == m.MatchId {
			g.room.Players = slices.DeleteFunc(g.room.Players, func(id string) bool { return id == p.PlayerId })
		}
		g.mu.Unlock()
	}
	began := time.Now()
	reason := g.play(ctx, m, false)
	g.finish()
	results := map[string]any{"winner": firstPlayer(m)}
	durationS := int(time.Since(began).Seconds())
	resp, err := g.agent.MatchEndedWithResponse(ctx, agentapi.MatchEnded{MatchId: m.MatchId, Reason: reason, DurationS: &durationS, Results: &results})
	g.mu.Lock()
	g.room = nil
	g.mu.Unlock()
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		return "", fmt.Errorf("mockgame: match/ended: %s", resp.Status())
	}
	return resp.JSON200.Next, nil
}

func (g *Game) start(m agentapi.MatchContext) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var players []string
	if g.cfg.Joins == JoinsSimulated {
		for _, p := range m.Players {
			players = append(players, p.PlayerId)
		}
		slices.Sort(players)
	}
	g.room = &room{ID: "room-" + m.MatchId, Match: m, Players: players, done: make(chan struct{})}
	select { // drop a stale end request from an earlier match
	case <-g.endRoom:
	default:
	}
}

// finish tells the connected players the match is over.
func (g *Game) finish() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room != nil && g.room.done != nil {
		close(g.room.done)
		g.room.done = nil
	}
}

// play waits for the match to end and returns why: its duration, an `end` call, a restart "now", or ctx. The match
// ends by its maxDurationS after allocatedAt at the latest (contract 1.0, plan P1.2 D15).
func (g *Game) play(ctx context.Context, m agentapi.MatchContext, level0 bool) string {
	limit := g.cfg.MatchDuration
	if m.MaxDurationS > 0 && !g.cfg.Misbehave.IgnoreMaxDuration {
		limit = min(limit, time.Until(m.AllocatedAt.Add(time.Duration(m.MaxDurationS)*time.Second)))
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	poll := time.NewTicker(g.cfg.Poll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return "abandoned"
		case <-timer.C:
			return "completed"
		case r := <-g.endRoom:
			return r
		case <-g.restartNow:
			return "restart"
		case <-poll.C:
			if level0 {
				if b, err := os.ReadFile(g.arena("restart")); err == nil && strings.TrimSpace(string(b)) == "now" {
					return "restart"
				}
			}
		}
	}
}

// Room returns the current room, if any.
func (g *Game) Room() (id string, players []string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room == nil {
		return "", nil, false
	}
	return g.room.ID, slices.Clone(g.room.Players), true
}

var errNoRoom = errors.New("no such room")
