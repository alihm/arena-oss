package gameapi

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/agentapi"
)

// Run watches the game until ctx ends: it starts level 0 when no hello comes in time, runs a level 0 game through
// .arena/ and port probes, ends a level 0 match by its ended file or its maximum duration, and trips the watchdog
// when a game holding a match stops sending heartbeats. Beside it, it reads the game's logs and crash dumps
// (logs.go).
func (s *Slot) Run(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.logs.run(ctx); close(done) }()
	defer func() { <-done }()
	t := time.NewTicker(s.cfg.ProbeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		s.tick(ctx)
	}
}

func (s *Slot) tick(ctx context.Context) {
	now := s.cfg.Now()
	s.mu.Lock()
	if !s.helloed && !s.level0 && now.Sub(s.started) >= s.cfg.HelloWithin {
		s.level0 = true
		s.cfg.Log.Info("no hello from the game: it runs at level 0", "within", s.cfg.HelloWithin)
	}
	level0 := s.level0
	s.mu.Unlock()
	if level0 {
		s.level0Tick(ctx, now)
		return
	}
	s.watchdog(now)
}

// level0Tick runs a level 0 game: Ready when its ports answer (or its ready file appears, when the build says so),
// a match confirmed when its port answers once match.json is written, and ended by .arena/ended or at its maximum
// duration, after which the game exits and the agent waits for it to come back.
func (s *Slot) level0Tick(ctx context.Context, now time.Time) {
	s.mu.Lock()
	var held *match
	for _, m := range s.matches {
		held = m
	}
	byFile := s.sc.GetReadiness() == natsapi.SlotConfig_READINESS_FILE
	awaitExit := s.awaitExit
	s.mu.Unlock()

	up := s.answers(ctx)
	if held == nil {
		ready := up
		if byFile {
			ready = s.exists(readyFile)
		}
		exited := awaitExit && !up
		s.mu.Lock()
		if awaitExit { // the game is ready again only once it has exited
			ready = false
		}
		if exited { // the restart it was asked for is done
			s.awaitExit, s.restart = false, false
		}
		changed := s.gameReady != ready
		s.gameReady = ready
		s.mu.Unlock()
		if exited {
			if err := s.flagFile(restartFile, false, ""); err != nil {
				s.cfg.Log.Error("gameapi: restart file", "err", err)
			}
		}
		if changed || exited {
			s.cfg.Changed()
		}
		return
	}
	id := held.ctx.MatchId
	if !held.confirmed {
		if up {
			s.confirm(id)
		}
		return
	}
	started := held.ctx.AllocatedAt
	if ended, results := s.takeEnded(); ended {
		s.level0Ended(id, "ended_file", now.Sub(started), results)
		return
	}
	if now.After(started.Add(time.Duration(held.ctx.MaxDurationS) * time.Second)) {
		if err := s.RequestRestart(true); err != nil {
			s.cfg.Log.Error("gameapi: restart file", "err", err)
		}
		s.level0Ended(id, "max_duration", now.Sub(started), nil)
	}
}

func (s *Slot) level0Ended(matchID, reason string, took time.Duration, results []byte) {
	s.mu.Lock()
	s.gameReady, s.awaitExit = false, true
	s.mu.Unlock()
	s.end(matchID, reason, int(took/time.Second), results, string(agentapi.Exit)) // a level 0 game always exits
}

// watchdog trips when a game of level 1 or more that holds a confirmed match has sent no heartbeat for Watchdog:
// it reports the silence, ends the game's matches and asks the game to restart (Architecture › The agent, step 7).
// Restarting the container through nodectl when the game does not exit comes with nodectl (milestone 2.6).
func (s *Slot) watchdog(now time.Time) {
	s.mu.Lock()
	var since time.Time
	for _, m := range s.matches {
		if m.confirmed && (since.IsZero() || m.ctx.AllocatedAt.Before(since)) {
			since = m.ctx.AllocatedAt
		}
	}
	if since.IsZero() { // the watchdog runs only while the game holds a confirmed match
		s.mu.Unlock()
		return
	}
	if s.lastBeat.After(since) {
		since = s.lastBeat
	}
	if s.tripped || now.Sub(since) < s.tun.watchdog {
		s.mu.Unlock()
		return
	}
	s.tripped = true
	lost := s.held()
	s.mu.Unlock()
	silent := now.Sub(since)
	s.cfg.Log.Warn("watchdog: the game holds a match and sends no heartbeats", "silent", silent)
	// The restart is asked for first, so the slot is not announced Ready between the match's end and it.
	if err := s.RequestRestart(true); err != nil {
		s.cfg.Log.Error("gameapi: restart file", "err", err)
	}
	for _, id := range lost {
		s.emit(id, &natsapi.MatchEvent{Event: &natsapi.MatchEvent_Watchdog_{Watchdog: &natsapi.MatchEvent_Watchdog{
			SilentS: uint32(silent / time.Second)}}})
		s.end(id, "watchdog", 0, nil, string(agentapi.Restart))
	}
}

// answers reports whether every container port of the game answers at GameHost.
func (s *Slot) answers(ctx context.Context) bool {
	if s.cfg.GameHost == "" {
		return false
	}
	for _, p := range s.cfg.Ports {
		if !Probe(ctx, s.cfg.GameHost, p.Container, s.cfg.ProbeTimeout) {
			return false
		}
	}
	return true
}

// Probe reports whether host:port answers, whatever the game's protocol: a TCP connection opens, or a UDP datagram
// is not refused. A UDP port is taken as open unless the host refuses it (ICMP port unreachable) within timeout,
// since a UDP game need not answer an empty datagram.
func Probe(ctx context.Context, host string, port int, timeout time.Duration) bool {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	d := net.Dialer{Timeout: timeout}
	if c, err := d.DialContext(ctx, "tcp", addr); err == nil {
		_ = c.Close()
		return true
	}
	c, err := d.DialContext(ctx, "udp", addr)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Write([]byte{0}); err != nil {
		return false
	}
	if err := c.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return false
	}
	_, err = c.Read(make([]byte, 1))
	var ne net.Error
	return err == nil || (errors.As(err, &ne) && ne.Timeout()) || !errors.Is(err, syscall.ECONNREFUSED)
}
