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

// Config configures a Slot. Zero values take the defaults named on each field; the tunable ones are the defaults of
// settings that fleet sends in the slot config and Apply puts in force (arena plan P1.2 D5, D27).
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
	// LogDir and DumpDir are GAME_LOG_DIR and GAME_DUMP_DIR, relative to the volume (default logs and crash).
	LogDir, DumpDir string
	// LogBytesPerMinute caps the log bytes sent per minute per match (default 1 MiB), LogLineBytes a line (8 KiB),
	// LogMaxFiles the files followed (32); LogFlush is how often the logs are read and sent (1 s).
	LogBytesPerMinute, LogLineBytes, LogMaxFiles int
	LogFlush                                     time.Duration
	// DumpScan is how often crash dumps are looked for (10 s); DumpHashMax the largest hashed (256 MiB).
	DumpScan    time.Duration
	DumpHashMax int64
	// ExpiryMargin is the time a match may need beyond the build's maximum before the term ends (15 min).
	ExpiryMargin time.Duration
	// Keys returns the join-token key named kid, asking allocator again for one it does not have.
	Keys func(ctx context.Context, kid string) (json.RawMessage, bool)
	// Events receives every match event; Changed is called whenever what the agent announces changes.
	Events  func(*natsapi.MatchEvent)
	Changed func()
	// Logs receives each batch of log lines and crash dumps, for slot.<id>.logs.
	Logs func(*natsapi.LogBatch)
	Now  func() time.Time
	Log  *slog.Logger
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
	def(&c.LogFlush, time.Second)
	def(&c.DumpScan, 10*time.Second)
	def(&c.ExpiryMargin, 15*time.Minute)
	num := func(n *int, v int) {
		if *n == 0 {
			*n = v
		}
	}
	num(&c.EventsPerSecond, 100)
	num(&c.LogBytesPerMinute, 1<<20)
	num(&c.LogLineBytes, 8<<10)
	num(&c.LogMaxFiles, 32)
	if c.DumpHashMax == 0 {
		c.DumpHashMax = 256 << 20
	}
	if c.LogDir == "" {
		c.LogDir = "logs"
	}
	if c.DumpDir == "" {
		c.DumpDir = "crash"
	}
	if c.Logs == nil {
		c.Logs = func(*natsapi.LogBatch) {}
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
	// TermEnding: the match could outlast the slot's term; Cancelling: fleet marked the slot for cancellation
	// (Architecture › The agent, step 11).
	TermEnding = "term_ending"
	Cancelling = "cancelling"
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

	logs *logs // the game's logs and crash dumps; see logs.go

	mu        sync.Mutex
	tun       tunables            // the settings in force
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
	s := &Slot{cfg: cfg, started: cfg.Now(), root: root, matches: map[string]*match{}, offered: make(chan struct{}),
		tun: cfg.tunables()}
	s.logs = newLogs(s)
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

// Apply sets the slot's config from fleet (arena plan P1.2 D23): it gives .arena/ to the game's user, puts the
// agent's settings in force at once (D27; a new heartbeat interval reaches a game at its next hello, which is the
// only time the contract tells it), and lets the slot take matches.
func (s *Slot) Apply(sc *natsapi.SlotConfig) error {
	if err := s.prepareVolume(int(sc.GetGameUid()), int(sc.GetGameGid())); err != nil {
		return err
	}
	s.mu.Lock()
	s.sc = sc
	s.tun = s.cfg.tunables().with(sc.GetSettings())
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
	case s.termGuard(ctx.MaxDurationS) != "":
		return ctx, s.termGuard(ctx.MaxDurationS)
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
	s.matches[id] = &match{ctx: ctx, timer: time.AfterFunc(s.tun.confirm, func() { s.unconfirmed(id) })}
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
	within := s.tun.confirm
	s.mu.Unlock()
	s.cfg.Log.Warn("the game did not confirm a match", "match", matchID, "within", within)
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
	g.Ready = s.sc != nil && s.gameReady && !s.drain && !s.restart && free && s.termGuard(0) == ""
	return g
}

// termGuard says why the slot takes no match of maxDurationS seconds now, or "": fleet marked it for
// cancellation, or the match could outlast its term, which only a confirmed extension allows (Architecture › The
// agent, step 11). The match may take the build's maximum match length, or its own maximum when the build sets
// none, plus the expiry margin. s.mu is held.
func (s *Slot) termGuard(maxDurationS int) string {
	switch {
	case s.sc.GetCancelling():
		return Cancelling
	case s.sc.GetTermEnd() == nil || s.sc.GetExtensionConfirmed():
		return ""
	}
	length := time.Duration(s.sc.GetMaxMatchS()) * time.Second
	if length == 0 {
		length = time.Duration(maxDurationS) * time.Second
	}
	if s.cfg.Now().Add(length + s.tun.expiryMargin).After(s.sc.GetTermEnd().AsTime()) {
		return TermEnding
	}
	return ""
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
