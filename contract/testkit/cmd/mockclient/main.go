// Command mockclient is a test client for the mock game (contract/testkit/mockclient): the conformance suite runs it
// as a build's test client (arena plan P1.2 D14), with the environment every test client gets:
//
//	GAME_HOST, GAME_PORT     where the game serves the match (its container name and the match's container port)
//	MATCH_ID, PLAYER_ID      the match and the player to join as
//	SEAT                     the player's seat token
//	SLOT_CERT_SHA256         the slot certificate's SHA-256 (hex), to pin for QUIC and WebTransport
//
// and its own: MOCKCLIENT_TRANSPORT (a mockwire transport, default udp) and MOCKCLIENT_WITHIN (how long to try for
// a verdict and then wait for the match to end, default 2m). It exits 0 once the game gave a verdict (an admitted
// player also waits for the end of the match), 1 when it got none.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockclient"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "mockclient:", err)
		os.Exit(1)
	}
}

func run() error {
	port, err := strconv.Atoi(os.Getenv("GAME_PORT"))
	if err != nil {
		return fmt.Errorf("GAME_PORT: %w", err)
	}
	t := mockclient.Target{Transport: os.Getenv("MOCKCLIENT_TRANSPORT"), Host: os.Getenv("GAME_HOST"), Port: port,
		Pin: os.Getenv("SLOT_CERT_SHA256")}
	if t.Transport == "" {
		t.Transport = mockwire.UDP
	}
	within := 2 * time.Minute
	if v := os.Getenv("MOCKCLIENT_WITHIN"); v != "" {
		if within, err = time.ParseDuration(v); err != nil {
			return fmt.Errorf("MOCKCLIENT_WITHIN: %w", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	j := mockwire.Join{MatchID: os.Getenv("MATCH_ID"), PlayerID: os.Getenv("PLAYER_ID"), Seat: os.Getenv("SEAT")}
	s, reply, err := mockclient.Join(ctx, t, j)
	if err != nil {
		return err
	}
	if !reply.Ok {
		fmt.Printf("refused over %s: %s\n", t.Transport, reply.Reason)
		return nil
	}
	defer s.Close()
	fmt.Printf("admitted over %s\n", t.Transport)
	if err := s.Wait(ctx); err != nil {
		fmt.Printf("left before the match ended: %v\n", err)
		return nil
	}
	fmt.Println("the match ended")
	return nil
}
