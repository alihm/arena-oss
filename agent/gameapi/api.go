package gameapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
)

// secretPath is where the game finds the slot secret (Architecture › Game server contract, Shared volume layout).
const secretPath = "/data/.arena/secret"

// server implements the agent API (contract/openapi/agent.yaml).
type server struct{ s *Slot }

func errorBody(code, msg string) agentapi.Error {
	var e agentapi.Error
	e.Error.Code, e.Error.Message = code, msg
	return e
}

// Hello accepts the highest level the game's capabilities support. A new hello is a new game process: the matches
// the previous one held are over, and a restart it was asked for is done.
func (h *server) Hello(_ context.Context, req agentapi.HelloRequestObject) (agentapi.HelloResponseObject, error) {
	s, hello := h.s, *req.Body
	major, _, _ := strings.Cut(hello.Contract, ".")
	if major != strconv.Itoa(testkit.Major) {
		return agentapi.Hello409JSONResponse(errorBody("unsupported_contract", "this agent supports contract "+testkit.Contract)), nil
	}
	var caps []string
	if hello.Capabilities != nil {
		caps = *hello.Capabilities
	}
	level := testkit.Level(hello.Level, caps)
	accepted := []string{}
	known := append(testkit.Capabilities(3), "multiroom") // contract level 3 is the highest
	for _, c := range caps {
		if slices.Contains(known, c) && !slices.Contains(accepted, c) {
			accepted = append(accepted, c)
		}
	}
	s.mu.Lock()
	lost := s.held()
	s.helloed, s.level0, s.level, s.gameReady, s.awaitExit = true, false, level, false, false
	s.restart, s.lastBeat, s.tripped = false, time.Time{}, false
	heartbeat := s.tun.heartbeat
	s.mu.Unlock()
	for _, id := range lost {
		s.end(id, "game_restarted", 0, nil, "")
	}
	_ = s.flagFile(restartFile, false, "")
	s.cfg.Log.Info("the game said hello", "level", level, "capabilities", accepted)
	s.cfg.Changed()
	sp := secretPath
	return agentapi.Hello200JSONResponse{SlotId: s.cfg.SlotID, Contract: testkit.Contract, Level: level,
		Accepted: accepted, HeartbeatMs: int(heartbeat / time.Millisecond), SecretPath: &sp}, nil
}

// held lists the matches the slot holds. s.mu is held.
func (s *Slot) held() []string {
	ids := make([]string, 0, len(s.matches))
	for id := range s.matches {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Ready without a match makes the slot Ready; with one, it confirms that match.
func (h *server) Ready(_ context.Context, req agentapi.ReadyRequestObject) (agentapi.ReadyResponseObject, error) {
	if req.Body != nil && req.Body.MatchId != nil {
		h.s.confirm(*req.Body.MatchId)
		return agentapi.Ready204Response{}, nil
	}
	h.s.mu.Lock()
	h.s.gameReady = true
	h.s.mu.Unlock()
	h.s.cfg.Changed()
	return agentapi.Ready204Response{}, nil
}

// GetAllocation hands out the next match, waiting up to ?wait= seconds (at most MaxWait) for one.
func (h *server) GetAllocation(ctx context.Context, req agentapi.GetAllocationRequestObject) (agentapi.GetAllocationResponseObject, error) {
	s := h.s
	wait := time.Duration(0)
	if req.Params.Wait != nil {
		wait = min(time.Duration(*req.Params.Wait)*time.Second, s.cfg.MaxWait)
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		if len(s.pending) > 0 {
			m := s.pending[0]
			s.pending = s.pending[1:]
			s.mu.Unlock()
			return agentapi.GetAllocation200JSONResponse(m), nil
		}
		offered := s.offered
		s.mu.Unlock()
		select {
		case <-offered:
		case <-deadline.C:
			return agentapi.GetAllocation204Response{}, nil
		case <-ctx.Done():
			return agentapi.GetAllocation204Response{}, nil
		}
	}
}

// Heartbeat keeps the watchdog quiet, records each match's players, and returns the drain and restart flags.
func (h *server) Heartbeat(_ context.Context, req agentapi.HeartbeatRequestObject) (agentapi.HeartbeatResponseObject, error) {
	s := h.s
	s.mu.Lock()
	s.lastBeat, s.tripped = s.cfg.Now(), false
	for _, l := range req.Body.Matches {
		if m := s.matches[l.MatchId]; m != nil {
			m.players = l.Players
		}
	}
	reply := agentapi.Heartbeat200JSONResponse{Drain: s.drain, Restart: s.restart}
	s.mu.Unlock()
	return reply, nil
}

// PlayerJoined checks the player's join token offline (arena plan P1.2 D22).
func (h *server) PlayerJoined(ctx context.Context, req agentapi.PlayerJoinedRequestObject) (agentapi.PlayerJoinedResponseObject, error) {
	j := *req.Body
	v := h.s.verifySeat(ctx, j.MatchId, j.PlayerId, j.Seat)
	if !v.Ok {
		h.s.cfg.Log.Info("a seat refused", "match", j.MatchId, "player", j.PlayerId, "reason", *v.Reason)
	}
	return agentapi.PlayerJoined200JSONResponse(v), nil
}

func (s *Slot) verifySeat(ctx context.Context, matchID, playerID, seat string) agentapi.JoinVerdict {
	refused := func(reason string) agentapi.JoinVerdict { return agentapi.JoinVerdict{Ok: false, Reason: &reason} }
	s.mu.Lock()
	held := s.matches[matchID] != nil
	s.mu.Unlock()
	if !held {
		return refused(jointoken.WrongMatch)
	}
	_, err := jointoken.Verify(seat, func(kid string) (json.RawMessage, bool) { return s.cfg.Keys(ctx, kid) },
		jointoken.Want{Slot: s.cfg.SlotID, Match: matchID, Player: playerID, Now: s.cfg.Now()})
	var r *jointoken.Refused
	switch {
	case errors.As(err, &r):
		return refused(r.Reason)
	case err != nil:
		return refused(jointoken.BadSignature)
	}
	return agentapi.JoinVerdict{Ok: true}
}

// PlayerLeft frees the seat; nothing is kept of it yet.
func (h *server) PlayerLeft(_ context.Context, req agentapi.PlayerLeftRequestObject) (agentapi.PlayerLeftResponseObject, error) {
	h.s.cfg.Log.Debug("a player left", "match", req.Body.MatchId, "player", req.Body.PlayerId)
	return agentapi.PlayerLeft204Response{}, nil
}

// MatchEnded ends the match and tells the game what to do next.
func (h *server) MatchEnded(_ context.Context, req agentapi.MatchEndedRequestObject) (agentapi.MatchEndedResponseObject, error) {
	s, e := h.s, *req.Body
	s.mu.Lock()
	next := s.next()
	if next != agentapi.Reset {
		s.gameReady = false // the process exits; its successor says hello and ready again
	}
	s.mu.Unlock()
	var results json.RawMessage
	if e.Results != nil {
		results, _ = json.Marshal(*e.Results)
	}
	duration := 0
	if e.DurationS != nil {
		duration = *e.DurationS
	}
	s.end(e.MatchId, e.Reason, duration, results, string(next))
	return agentapi.MatchEnded200JSONResponse{Next: next}, nil
}

// PostLogs forwards the SDK's log lines to slot.<id>.logs, within the per-match cap (arena plan P1.2 T05). Each
// line is checked before any is kept; a line's fields follow its message as JSON.
func (h *server) PostLogs(_ context.Context, req agentapi.PostLogsRequestObject) (agentapi.PostLogsResponseObject, error) {
	sc := bufio.NewScanner(req.Body)
	var lines []agentapi.LogLine
	for sc.Scan() {
		var l agentapi.LogLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return agentapi.PostLogsdefaultJSONResponse{Body: errorBody("bad_log_line", err.Error()), StatusCode: http.StatusBadRequest}, nil
		}
		lines = append(lines, l)
	}
	if err := sc.Err(); err != nil {
		return agentapi.PostLogsdefaultJSONResponse{Body: errorBody("bad_log_line", err.Error()), StatusCode: http.StatusBadRequest}, nil
	}
	for _, l := range lines {
		text := l.Msg
		if l.Fields != nil && len(*l.Fields) > 0 {
			if b, err := json.Marshal(*l.Fields); err == nil {
				text += " " + string(b)
			}
		}
		h.s.AddLog(l.Ts, SourceSDK, l.Level, text)
	}
	return agentapi.PostLogs204Response{}, nil
}

// GetSlot returns the slot's facts.
func (h *server) GetSlot(context.Context, agentapi.GetSlotRequestObject) (agentapi.GetSlotResponseObject, error) {
	s := h.s
	s.mu.Lock()
	draining := s.drain
	s.mu.Unlock()
	ports := []agentapi.PortMapping{}
	for _, p := range s.cfg.Ports {
		ports = append(ports, agentapi.PortMapping{Port: p.Public, ContainerPort: p.Container})
	}
	return agentapi.GetSlot200JSONResponse{SlotId: s.cfg.SlotID, Draining: draining, PublicPorts: ports}, nil
}

// GetConfig serves the game's configuration, empty until milestone 2.1 (arena plan P1.2 Q3). With since equal to
// the current version it waits, as the contract allows, and ends the wait with 204.
func (h *server) GetConfig(ctx context.Context, req agentapi.GetConfigRequestObject) (agentapi.GetConfigResponseObject, error) {
	const version = ""
	if req.Params.Since != nil && *req.Params.Since == version {
		wait := h.s.cfg.MaxWait
		if req.Params.Wait != nil {
			wait = min(time.Duration(*req.Params.Wait)*time.Second, wait)
		}
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
		return agentapi.GetConfig204Response{}, nil
	}
	return agentapi.GetConfig200JSONResponse{Version: version, Settings: map[string]any{}, Secrets: map[string]string{}}, nil
}

// PostEvents accepts custom events within the rate limit; forwarding them to ingest comes with level 2's services.
func (h *server) PostEvents(_ context.Context, req agentapi.PostEventsRequestObject) (agentapi.PostEventsResponseObject, error) {
	s, n := h.s, len(*req.Body)
	now := s.cfg.Now()
	s.mu.Lock()
	s.events = slices.DeleteFunc(s.events, func(t time.Time) bool { return now.Sub(t) >= time.Second })
	over := len(s.events)+n > s.tun.events
	if !over {
		for range n {
			s.events = append(s.events, now)
		}
	}
	s.mu.Unlock()
	if over {
		return agentapi.PostEvents429JSONResponse(errorBody("rate_limited", "over the events rate limit")), nil
	}
	return agentapi.PostEvents204Response{}, nil
}

// PostCapacity accepts a level 3 game's free rooms; announcing rooms is level 3's (Phase 6).
func (h *server) PostCapacity(context.Context, agentapi.PostCapacityRequestObject) (agentapi.PostCapacityResponseObject, error) {
	return agentapi.PostCapacity204Response{}, nil
}
