// Command mockagent runs the mock agent (contract/testkit/mockagent) in its own container, as the conformance suite
// does (arena plan P1.2 T02, D11):
//
//	mockagent serve [-agent :7070] [-driver 127.0.0.1:7090] [-data /game] [-slot id] [-heartbeat-ms 5000]
//	                [-game-uid n] [-game-gid n]
//	mockagent pipe <addr>   copies standard input to addr and addr to standard output (the driver's transport)
//	mockagent listening     prints the listening sockets of this network namespace as JSON
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "mockagent:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: mockagent serve | pipe <addr> | listening")
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "pipe":
		if len(args) != 2 {
			return errors.New("usage: mockagent pipe <addr>")
		}
		return mockagent.Pipe(args[1], os.Stdin, os.Stdout)
	case "listening":
		s, err := mockagent.Listening("/proc/net")
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(s)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	agentAddr := fs.String("agent", ":7070", "agent API address (contract D1: 7070, not published)")
	driverAddr := fs.String("driver", "127.0.0.1:7090", "driver API address, on loopback")
	data := fs.String("data", "/game", "the game's volume as the agent sees it")
	slot := fs.String("slot", "", "slot ID")
	beat := fs.Int("heartbeat-ms", 0, "heartbeat interval asked for in the hello reply (default 5000)")
	uid := fs.Int("game-uid", -1, "the game's user: owns .arena/ and the files written there (default: unchanged)")
	gid := fs.Int("game-gid", -1, "the game's group (default: the game's user)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := mockagent.Config{SlotID: *slot, DataDir: *data, HeartbeatMs: *beat}
	if *uid >= 0 {
		cfg.GameUID = uid
	}
	if *gid >= 0 {
		cfg.GameGID = gid
	}
	a, err := mockagent.New(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	servers := []*http.Server{
		{Addr: *agentAddr, Handler: a.Handler(), ReadHeaderTimeout: time.Minute},
		{Addr: *driverAddr, Handler: a.Driver(), ReadHeaderTimeout: time.Minute},
	}
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() { errs <- s.ListenAndServe() }()
	}
	log.Info("mock agent serving", "agent", *agentAddr, "driver", *driverAddr, "data", *data)
	select {
	case err = <-errs:
	case <-ctx.Done():
	}
	for _, s := range servers {
		_ = s.Close()
	}
	return err
}
