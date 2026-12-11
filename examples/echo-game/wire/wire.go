// Package wire is the echo game's own protocol between players and the game: one JSON message per UDP datagram. It
// is the example's, not the Arena Contract's: a game speaks whatever protocol it likes to its players, and only tells
// the agent who joined, who left and when the match ended (examples/echo-game/README.md).
package wire

import "encoding/json"

// The message types.
const (
	// Join is a player's request to join a match with its seat token (player → game, resent until answered).
	Join = "join"
	// Joined admits the player (game → player).
	Joined = "joined"
	// Refused turns the player away, with a Reason (game → player).
	Refused = "refused"
	// Echo carries Data; the game sends it back to the player who sent it. Players also use it to stay connected.
	Echo = "echo"
	// Leave is a player leaving (player → game).
	Leave = "leave"
	// Ended tells a player the match is over (game → player).
	Ended = "ended"
)

// Reasons a game refuses a player with, besides the agent's own (bad_signature, expired, ...).
const (
	// NoMatch: the game is not running that match (yet): the player may try again.
	NoMatch = "no_match"
	// NotJoined: the player sent something before joining, or after its match ended.
	NotJoined = "not_joined"
)

// MaxSize is the largest datagram either side sends or reads.
const MaxSize = 1200

// Message is one datagram.
type Message struct {
	Type     string `json:"type"`
	MatchID  string `json:"matchId,omitempty"`
	PlayerID string `json:"playerId,omitempty"`
	Seat     string `json:"seat,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Data     string `json:"data,omitempty"`
}

// Encode returns m as a datagram.
func Encode(m Message) []byte {
	b, _ := json.Marshal(m) // a struct of strings always marshals
	return b
}

// Decode reads a datagram.
func Decode(b []byte) (Message, error) {
	var m Message
	err := json.Unmarshal(b, &m)
	return m, err
}
