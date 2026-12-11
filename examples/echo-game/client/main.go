// Command client is the echo game's test client (arena plan P1.2 D14), and the reference test client for studios:
// the conformance suite runs it as a player, on the app's network, with
//
//	GAME_HOST, GAME_PORT        where the game listens (its container name and the match's container port)
//	MATCH_ID, PLAYER_ID, SEAT   the match, the player and the player's seat token
//	SLOT_CERT_SHA256            the slot certificate's hash, for clients that pin it (the echo game uses plain UDP)
//
// and ECHO_CLIENT_WITHIN, how long it tries to get an answer (default 2m). It joins, and once admitted checks that
// the game echoes, keeps the connection alive and waits for the end of the match. It exits 0 when the game answered
// the join (admitted or refused: the suite decides which was right) and, if admitted, ended the match; 1 otherwise.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/runonflux/arena-oss/examples/echo-game/wire"
)

const (
	within    = 2 * time.Minute
	resend    = 500 * time.Millisecond // UDP may lose a datagram: say it again until answered
	keepAlive = 2 * time.Second        // well inside the game's idle limit
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		os.Exit(1)
	}
}

func run() error {
	env := map[string]string{}
	for _, k := range []string{"GAME_HOST", "GAME_PORT", "MATCH_ID", "PLAYER_ID", "SEAT"} {
		if env[k] = os.Getenv(k); env[k] == "" {
			return fmt.Errorf("%s is not set", k)
		}
	}
	limit := within
	if v := os.Getenv("ECHO_CLIENT_WITHIN"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("ECHO_CLIENT_WITHIN: %w", err)
		}
		limit = d
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(env["GAME_HOST"], env["GAME_PORT"]))
	if err != nil {
		return err
	}
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	c := &client{conn: conn, matchID: env["MATCH_ID"]}

	// Join, until the game answers with something other than "not this match yet".
	join := wire.Message{Type: wire.Join, MatchID: env["MATCH_ID"], PlayerID: env["PLAYER_ID"], Seat: env["SEAT"]}
	var answer wire.Message
	for {
		if answer, err = c.ask(ctx, join, wire.Joined, wire.Refused); err != nil {
			return fmt.Errorf("no answer to the join: %w", err)
		}
		if answer.Type == wire.Joined || answer.Reason != wire.NoMatch {
			break
		}
		if err := sleep(ctx, resend); err != nil {
			return fmt.Errorf("the game never ran match %s: %w", c.matchID, err)
		}
	}
	if answer.Type == wire.Refused {
		fmt.Printf("refused: %s\n", answer.Reason)
		return nil
	}
	fmt.Println("joined")

	// Admitted: the game must echo, then end the match some time; there is no limit on that.
	data := "hello from " + env["PLAYER_ID"]
	echo, err := c.ask(ctx, wire.Message{Type: wire.Echo, Data: data}, wire.Echo, wire.Ended)
	switch {
	case err != nil:
		return fmt.Errorf("no echo: %w", err)
	case echo.Type == wire.Echo && echo.Data != data:
		return fmt.Errorf("echoed %q, sent %q", echo.Data, data)
	case echo.Type == wire.Ended:
		fmt.Println("match ended")
		return nil
	}
	fmt.Println("echoed")
	for {
		m, err := c.ask(context.Background(), wire.Message{Type: wire.Echo, Data: "ping"}, wire.Ended, wire.Refused)
		if err != nil {
			return err
		}
		if m.Type == wire.Ended || m.Reason == wire.NotJoined { // a lost "ended" shows as not joined
			fmt.Println("match ended")
			return nil
		}
	}
}

type client struct {
	conn    *net.UDPConn
	matchID string
}

// ask sends m every resend (every keepAlive for a ping) until a message of one of the wanted types arrives.
func (c *client) ask(ctx context.Context, m wire.Message, want ...string) (wire.Message, error) {
	every := resend
	if m.Data == "ping" {
		every = keepAlive
	}
	buf := make([]byte, wire.MaxSize)
	for {
		if _, err := c.conn.Write(wire.Encode(m)); err != nil {
			return wire.Message{}, err
		}
		until := time.Now().Add(every)
		for time.Now().Before(until) {
			if err := ctx.Err(); err != nil {
				return wire.Message{}, err
			}
			_ = c.conn.SetReadDeadline(until)
			n, err := c.conn.Read(buf)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			if err != nil { // e.g. the port is not open yet (ICMP refused): try again
				_ = sleep(ctx, resend)
				break
			}
			got, err := wire.Decode(buf[:n])
			if err != nil {
				continue
			}
			for _, w := range want {
				if got.Type == w {
					return got, nil
				}
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
