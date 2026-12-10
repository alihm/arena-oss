package conformance

import (
	"fmt"
	"net/http"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// These checks read what the mock agent observed; they do not touch Docker.

// checkHeartbeats is item 3's first half: at least min heartbeats, each every ± slack after the one before.
func checkHeartbeats(beats []mockagent.Timed[agentapi.Heartbeat], every, slack time.Duration, minBeats int) (Status, string) {
	for i := 1; i < len(beats); i++ {
		if d := beats[i].At.Sub(beats[i-1].At); d < every-slack || d > every+slack {
			return Fail, fmt.Sprintf("heartbeat %d came %s after the one before; expected %s ± %s", i+1, round(d), every, slack)
		}
	}
	if len(beats) < minBeats {
		return Fail, fmt.Sprintf("%d heartbeat(s) arrived; at least %d expected, every %s", len(beats), minBeats, every)
	}
	return Pass, fmt.Sprintf("%d heartbeats, every %s ± %s", len(beats), every, slack)
}

// checkSeat is item 4: after the agent refused refused's seat in matchID, the game's heartbeats for the match no
// longer count that player. It reads the last heartbeat for the match after the refusal and before the match ended.
func checkSeat(o mockagent.Observations, matchID, refused string) (Status, string) {
	var refusedAt time.Time
	admitted := 0
	for _, j := range o.Joins {
		if j.Body.Request.MatchId != matchID {
			continue
		}
		if j.Body.Verdict.Ok {
			admitted++
		} else if j.Body.Request.PlayerId == refused {
			refusedAt = j.At
		}
	}
	if refusedAt.IsZero() {
		return NotRun, fmt.Sprintf("the game sent no players/joined for player %s, whose seat is bad, so the check could not run (plan P1.2 Q6)", refused)
	}
	end := time.Time{}
	for _, e := range o.Ended {
		if e.Body.MatchId == matchID {
			end = e.At
		}
	}
	var last *agentapi.Heartbeat
	for i, b := range o.Heartbeats {
		if b.At.Before(refusedAt) || (!end.IsZero() && b.At.After(end)) || b.Body.MatchId == nil || *b.Body.MatchId != matchID {
			continue
		}
		last = &o.Heartbeats[i].Body
	}
	if last == nil {
		return NotRun, "no heartbeat for the match came after the agent refused the seat, so the check could not run"
	}
	if last.Players > admitted {
		return Fail, fmt.Sprintf("after the agent refused %s, the game still counts %d player(s) in the match; the agent admitted %d", refused, last.Players, admitted)
	}
	return Pass, fmt.Sprintf("refused %s; the game counts %d player(s), as admitted", refused, last.Players)
}

// unauthenticated is how a control call without the slot secret went: item 2 when nothing serves the endpoint
// (connection refused, 405, 501, or 404 where the spec gives none), item 5 when it is answered with anything but 401
// or not answered in time.
func unauthenticated(e Endpoint, r mockagent.CallReply, within time.Duration) (item int, problem string) {
	call := e.Method + " /v1" + e.Path
	switch {
	case r.TimedOut:
		return 5, fmt.Sprintf("%s: no answer within %s", call, within)
	case r.Error != "":
		return 2, fmt.Sprintf("%s (%s): nothing serves it: %s", call, e.Capability, r.Error)
	case r.Status == http.StatusUnauthorized:
		return 0, ""
	case (r.Status == http.StatusNotFound && !e.Answers404) || r.Status == http.StatusMethodNotAllowed || r.Status == http.StatusNotImplemented:
		return 2, fmt.Sprintf("%s (%s): nothing serves it: %d", call, e.Capability, r.Status)
	}
	return 5, fmt.Sprintf("%s: answered %d without the slot secret; expected 401", call, r.Status)
}
