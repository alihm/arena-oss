// Package gameapi is the agent's side of the game server contract (arena plan P1.2 T04; FluxArena Architecture ›
// The agent, steps 3 and 5–8): it serves the agent API to the game, hands it matches through the long-poll and
// .arena/match.json, checks joining players' seats, watches heartbeats, and runs a level 0 game through files and
// port probes. What it learns about matches it reports as agent.v1.MatchEvent values, which the agent publishes on
// slot.<id>.match.
package gameapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// Port is one match port: players reach Container at Public.
type Port struct{ Public, Container int }

// Config configures a Slot. Zero times take the defaults named on each field; they are the defaults of settings
// that arrive over NATS (arena plan P1.2 D5, T05).
type Config struct {
	SlotID string
	// DataDir is the game's volume as the agent sees it (/game in a slot); .arena/ is made there.
	DataDir string
	// GameHost is where the game container answers (GAME_HOST, fluxgame_<app>); level 0 readiness probes it.
	GameHost string
	// Ports are the slot's match ports.
	Ports []Port
	// HeartbeatEvery is the interval the hello reply asks for (default 5 s).
	HeartbeatEvery time.Duration
	// Watchdog is how long a game holding a match may go without a heartbeat (default 15 s, three heartbeats).
	Watchdog time.Duration
	// ConfirmWithin is how long the game has to confirm a match (default 30 s).
	ConfirmWithin time.Duration
	// HelloWithin is how long after the agent starts a game may say hello; without one it runs at level 0
	// (default 60 s; Architecture › Game server contract, Versioning).
	HelloWithin time.Duration
	// MaxWait caps a long-poll (default 30 s).
	MaxWait time.Duration
	// ProbeEvery is the wait between level 0 checks and port probes (default 1 s); ProbeTimeout bounds one probe
	// (default 300 ms).
	ProbeEvery, ProbeTimeout time.Duration
	// EventsPerSecond caps POST /v1/events (default 100).
	EventsPerSecond int
	// Keys returns the join-token key named kid, asking allocator again for one it does not have.
	Keys func(ctx context.Context, kid string) (json.RawMessage, bool)
	// Events receives every match event; Changed is called whenever what the agent announces changes.
	Events  func(*natsapi.MatchEvent)
	Changed func()
	Now     func() time.Time
	Log     *slog.Logger
}

func (c *Config) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&c.HeartbeatEvery, 5*time.Second)
	def(&c.Watchdog, 15*time.Second)
	def(&c.ConfirmWithin, 30*time.Second)
	def(&c.HelloWithin, time.Minute)
	def(&c.MaxWait, 30*time.Second)
	def(&c.ProbeEvery, time.Second)
	def(&c.ProbeTimeout, 300*time.Millisecond)
	if c.EventsPerSecond == 0 {
		c.EventsPerSecond = 100
	}
	if c.Keys == nil {
		c.Keys = func(context.Context, string) (json.RawMessage, bool) { return nil, false }
	}
	if c.Events == nil {
		c.Events = func(*natsapi.MatchEvent) {}
	}
	if c.Changed == nil {
		c.Changed = func() {}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// The reasons Allocate refuses a match (agent.v1.AllocateReply).
const (
	NotReady   = "not_ready"
	Draining   = "draining"
	PortBusy   = "port_busy"
	NoConfig   = "no_config"
	Duplicate  = "duplicate"
	BadRequest = "bad_request"
)

// match is a match the slot holds, from allocation to its end.
type match struct {
	ctx       agentapi.MatchContext
	confirmed bool
	players   int
	timer     *time.Timer // fails the match when it is not confirmed in time
}

// Slot is the game's side of one slot.
type Slot struct {
	cfg     Config
	handler http.Handler
	started time.Time
	root    *os.Root // the game's volume; see volume.go

	mu        sync.Mutex
	sc        *natsapi.SlotConfig // nil until fleet sent it
	uid, gid  int                 // the game's user, who owns .arena/
	helloed   bool                // a game process said hello
	level     int                 // the level accepted at the last hello
	level0    bool                // no hello came in time: the game runs at level 0
	gameReady bool                // the game can take a match: ready at level 1+, its ports or ready file at level 0
	awaitExit bool                // level 0: a match ended; the game exits before it is ready again
	matches   map[string]*match
	pending   []agentapi.MatchContext // allocations the game has not taken through GET /v1/allocation
	offered   chan struct{}           // closed and replaced when an allocation is queued
	seq       int64
	drain     bool
	restart   bool // asked the game to exit with code 0 after its matches
	lastBeat  time.Time
	tripped   bool // the watchdog fired for the current silence
	events    []time.Time
}

// New returns the slot's game side; it serves nothing until Handler is mounted and Run runs.
func New(cfg Config) (*Slot, error) {
	cfg.defaults()
	if cfg.SlotID == "" || cfg.DataDir == "" || len(cfg.Ports) == 0 {
		return nil, errors.New("gameapi: SlotID, DataDir and Ports are required")
	}
	if err := os.MkdirAll(cfg.DataDir, dirMode); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	s := &Slot{cfg: cfg, started: cfg.Now(), root: root, matches: map[string]*match{}, offered: make(chan struct{})}
	s.handler = agentapi.HandlerFromMuxWithBaseURL(agentapi.NewStrictHandler(&server{s: s}, nil), http.NewServeMux(), "/v1")
	return s, nil
}

// NoHello runs the game at level 0 now, as if HelloWithin had passed: the conformance suite, which keeps its own
// hello deadline, says so in the agent's driver mode.
func (s *Slot) NoHello() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.helloed {
		s.level0 = true
	}
}

// Close releases the game's volume.
func (s *Slot) Close() error { return s.root.Close() }

// Handler serves the agent API under /v1, as at AGENT_URL.
func (s *Slot) Handler() http.Handler { return s.handler }

// Apply sets the slot's config from fleet (arena plan P1.2 D23): it gives .arena/ to the game's user, and lets the
// slot take matches.
func (s *Slot) Apply(sc *natsapi.SlotConfig) error {
	if err := s.prepareVolume(int(sc.GetGameUid()), int(sc.GetGameGid())); err != nil {
		return err
	}
	s.mu.Lock()
	s.sc = sc
	s.mu.Unlock()
	s.cfg.Changed()
	return nil
}

// Allocate hands m to the game, or says why not: one of the reasons above. The game takes it through GET
// /v1/allocation or .arena/match.json; its confirmation, or its failure after ConfirmWithin, arrives as a match
// event.
func (s *Slot) Allocate(m *natsapi.Match) (agentapi.MatchContext, string) {
	ctx, err := contextOf(m)
	if err != nil {
		return ctx, BadRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.sc == nil:
		return ctx, NoConfig
	case s.drain:
		return ctx, Draining
	case s.restart || !s.gameReady || (s.level0 && len(s.matches) > 0): // a level 0 game reads one match.json
		return ctx, NotReady
	case s.matches[ctx.MatchId] != nil:
		return ctx, Duplicate
	case !slices.Contains(s.cfg.Ports, Port{ctx.Port, ctx.ContainerPort}):
		return ctx, BadRequest
	}
	for _, h := range s.matches {
		if h.ctx.Port == ctx.Port {
			return ctx, PortBusy
		}
	}
	s.seq++
	ctx.Seq, ctx.SlotId, ctx.Contract = s.seq, s.cfg.SlotID, testkit.Contract
	if err := s.writeMatch(ctx); err != nil {
		s.cfg.Log.Error("gameapi: match.json", "match", ctx.MatchId, "err", err)
		return ctx, NotReady
	}
	id := ctx.MatchId
	s.matches[id] = &match{ctx: ctx, timer: time.AfterFunc(s.cfg.ConfirmWithin, func() { s.unconfirmed(id) })}
	s.pending = append(s.pending, ctx)
	close(s.offered)
	s.offered = make(chan struct{})
	go s.cfg.Changed()
	return ctx, ""
}

// contextOf is m as the contract's match context, without the fields the agent adds.
func contextOf(m *natsapi.Match) (agentapi.MatchContext, error) {
	if m.GetMatchId() == "" || m.GetPort() == 0 || m.GetContainerPort() == 0 || m.GetMaxDurationS() == 0 {
		return agentapi.MatchContext{}, errors.New("a match needs an ID, ports and a maximum duration")
	}
	c := agentapi.MatchContext{MatchId: m.GetMatchId(), MatchToken: m.GetMatchToken(), Port: int(m.GetPort()),
		ContainerPort: int(m.GetContainerPort()), MaxDurationS: int(m.GetMaxDurationS()),
		AllocatedAt: m.GetAllocatedAt().AsTime().UTC(), Players: []agentapi.Player{}}
	str := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	c.Build, c.Region, c.Mode, c.Map = str(m.GetBuild()), str(m.GetRegion()), str(m.GetMode()), str(m.GetMap())
	if m.GetBackfill() {
		b := true
		c.Backfill = &b
	}
	if len(m.GetConfigJson()) > 0 {
		var cfg map[string]any
		if err := json.Unmarshal(m.GetConfigJson(), &cfg); err != nil {
			return c, fmt.Errorf("config: %w", err)
		}
		c.Config = &cfg
	}
	for _, p := range m.GetPlayers() {
		pl := agentapi.Player{PlayerId: p.GetPlayerId(), Seat: p.GetSeat(), PartyId: str(p.GetPartyId())}
		if p.Team != nil {
			t := int(p.GetTeam())
			pl.Team = &t
		}
		if len(p.GetAttrsJson()) > 0 {
			var a map[string]any
			if err := json.Unmarshal(p.GetAttrsJson(), &a); err != nil {
				return c, fmt.Errorf("player %s attrs: %w", p.GetPlayerId(), err)
			}
			pl.Attrs = &a
		}
		c.Players = append(c.Players, pl)
	}
	if m.GetAllocatedAt() == nil {
		c.AllocatedAt = time.Now().UTC()
	}
	return c, nil
}

// SetDrain starts or stops draining: the game finishes its matches and takes no more (the heartbeat flag, and
// .arena/drain for a level 0 game).
func (s *Slot) SetDrain(on bool) error {
	s.mu.Lock()
	s.drain = on
	s.mu.Unlock()
	defer s.cfg.Changed()
	return s.flagFile(drainFile, on, "")
}

// RequestRestart asks the game to exit with code 0: after its matches, or at once with now (the heartbeat flag, and
// .arena/restart, holding "now" when now is set).
func (s *Slot) RequestRestart(now bool) error {
	s.mu.Lock()
	s.restart = true
	s.mu.Unlock()
	defer s.cfg.Changed()
	content := ""
	if now {
		content = "now"
	}
	return s.flagFile(restartFile, true, content)
}

// confirm marks matchID confirmed by the game.
func (s *Slot) confirm(matchID string) {
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil || m.confirmed {
		s.mu.Unlock()
		return
	}
	m.confirmed = true
	m.timer.Stop()
	s.mu.Unlock()
	s.emit(matchID, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Confirmed_{Confirmed: &natsapi.MatchEvent_Confirmed{}}})
	s.cfg.Changed()
}

// unconfirmed fails matchID if the game has not confirmed it.
func (s *Slot) unconfirmed(matchID string) {
	s.mu.Lock()
	m := s.matches[matchID]
	if m == nil || m.confirmed {
		s.mu.Unlock()
		return
	}
	s.forget(matchID)
	s.mu.Unlock()
	s.cfg.Log.Warn("the game did not confirm a match", "match", matchID, "within", s.cfg.ConfirmWithin)
	s.emit(matchID, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Failed_{Failed: &natsapi.MatchEvent_Failed{Reason: "not_confirmed"}}})
	s.cfg.Changed()
}

// end ends matchID and reports it.
func (s *Slot) end(matchID, reason string, durationS int, results json.RawMessage, next string) {
	s.mu.Lock()
	if s.matches[matchID] == nil {
		s.mu.Unlock()
		return
	}
	s.forget(matchID)
	s.mu.Unlock()
	s.emit(matchID, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Ended_{Ended: &natsapi.MatchEvent_Ended{
		Reason: reason, DurationS: uint32(max(durationS, 0)), ResultsJson: results, Next: next}}})
	s.cfg.Changed()
}

// forget drops matchID from what the slot holds, from the long-poll queue and from match.json. s.mu is held.
func (s *Slot) forget(matchID string) {
	if m := s.matches[matchID]; m != nil {
		m.timer.Stop()
	}
	delete(s.matches, matchID)
	s.pending = slices.DeleteFunc(s.pending, func(c agentapi.MatchContext) bool { return c.MatchId == matchID })
	s.removeMatch(matchID)
}

func (s *Slot) emit(matchID string, e *natsapi.MatchEvent) {
	e.SlotId, e.MatchId, e.At = s.cfg.SlotID, matchID, timestamppb.New(s.cfg.Now())
	s.cfg.Events(e)
}

// next is what the game does after a match: restart when asked to, exit when draining or when the build recycles
// by exit, reset otherwise (Architecture › The agent, step 8). s.mu is held.
func (s *Slot) next() agentapi.MatchEndedReplyNext {
	switch {
	case s.restart:
		return agentapi.Restart
	case s.drain, s.sc.GetRecycle() == natsapi.SlotConfig_RECYCLE_EXIT:
		return agentapi.Exit
	}
	return agentapi.Reset
}

// State is the game's state as the agent announces it.
func (s *Slot) State() *natsapi.Game {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := &natsapi.Game{Level: int32(s.level), Draining: s.drain, ConfigVersion: s.sc.GetVersion()}
	if !s.lastBeat.IsZero() {
		g.LastHeartbeat = timestamppb.New(s.lastBeat)
	}
	busy := map[int]bool{}
	for _, m := range s.matches {
		busy[m.ctx.Port] = true
		g.Matches = append(g.Matches, &natsapi.RunningMatch{MatchId: m.ctx.MatchId, PublicPort: uint32(m.ctx.Port),
			Players: uint32(m.players), Confirmed: m.confirmed})
	}
	slices.SortFunc(g.Matches, func(a, b *natsapi.RunningMatch) int { return int(a.PublicPort) - int(b.PublicPort) })
	free := len(busy) < len(s.cfg.Ports) && (!s.level0 || len(s.matches) == 0)
	g.Ready = s.sc != nil && s.gameReady && !s.drain && !s.restart && free
	return g
}

// FreePorts are the public ports no match holds.
func (s *Slot) FreePorts() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var free []int
	for _, p := range s.cfg.Ports {
		busy := false
		for _, m := range s.matches {
			busy = busy || m.ctx.Port == p.Public
		}
		if !busy {
			free = append(free, p.Public)
		}
	}
	return free
}
