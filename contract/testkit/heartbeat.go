package testkit

import "github.com/runonflux/arena-oss/contract/agentapi"

// Players returns the players a heartbeat reports for matchID, and whether it reports the match at all (arena plan
// P1.2 D20: a heartbeat lists every match the process holds).
func Players(h agentapi.Heartbeat, matchID string) (int, bool) {
	for _, m := range h.Matches {
		if m.MatchId == matchID {
			return m.Players, true
		}
	}
	return 0, false
}

// Beat is the heartbeat of a process that holds the given matches, each with its players; with none it lists no
// match, as between matches. Matches is never nil, since the contract requires the list.
func Beat(matches ...agentapi.MatchLoad) agentapi.Heartbeat {
	return agentapi.Heartbeat{Matches: append([]agentapi.MatchLoad{}, matches...)}
}
