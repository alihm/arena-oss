// Package testkit holds the contract's test doubles (arena plan P1.0 T08): mockgame, a game server implementing
// contract levels 0–3 with scriptable misbehaviour, and mockagent, an agent serving the agent API and calling the
// control API; mockclient, a player joining mockgame over UDP, TCP, WebSocket, QUIC or WebTransport, speaks
// mockwire, mockgame's own join protocol (arena plan P1.2 D14). Both are built on the generated clients and servers in contract/agentapi and contract/controlapi. The
// conformance suite (contract/conformance, arena plan P1.2 T02) runs games against mockagent in its own container
// (cmd/mockagent, images/mockagent) and checks itself against mockgame's image (cmd/mockgame); the walking skeleton
// (P1.0 T10) runs mockgame beside its stub agent.
package testkit

import "slices"

// Contract is the contract version the test doubles speak.
const Contract = "1.0"

// Major is the contract major version they support.
const Major = 1

// Required lists the capabilities each level needs on top of the level below (FluxArena Architecture › Game server
// contract, level table): level 2's control API and level 3's framework features. Level 1 needs none.
var Required = map[int][]string{
	2: {"drain", "restart", "rooms", "kick", "broadcast", "config.reload", "loglevel", "metrics"},
	3: {"capacity", "snapshot", "restore", "replay", "spectate", "profile"},
}

// Optional lists capabilities a game may add at any level of 2 or more without them deciding its level.
var Optional = []string{"pause", "commands", "tls.reload"}

// Capabilities returns every capability a game of level declares when it serves all it may: the required ones of each
// level up to level, and the optional ones from level 2.
func Capabilities(level int) []string {
	var caps []string
	for l := 2; l <= level; l++ {
		caps = append(caps, Required[l]...)
	}
	if level >= 2 {
		caps = append(caps, Optional...)
	}
	return caps
}

// Level returns the highest level, at most declared, whose required capabilities are all in caps: a game that
// declares level 2 without `drain` runs as level 1 (Architecture › Handshake).
func Level(declared int, caps []string) int {
	level := min(declared, 1)
	for l := 2; l <= declared; l++ {
		for _, c := range Required[l] {
			if !slices.Contains(caps, c) {
				return level
			}
		}
		level = l
	}
	return level
}
