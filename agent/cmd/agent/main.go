// Command agent is the FluxArena agent, the entrypoint of the agent container that runs beside every game server
// (Architecture › The agent; package agent). Without arguments it runs the slot from its environment: SLOT_ID,
// BOOTSTRAP_TOKEN, NATS_URLS, GAME_HOST, GAME_PORTS, PUBLIC_PORTS, and FLUX_NODE_HOST_IP, which FluxOS sets;
// AGENT_STATE_DIR moves its state folder from /agent and AGENT_GAME_DIR the game's volume from /game. NATS_CA_SHA256,
// the SHA-256 of a CA certificate in hex, makes every NATS connection TLS verified against that CA alone, which the
// server presents in its chain (arena plan P1.2 D33); without it a tls:// URL is checked with the system's roots.
//
// For the conformance suite (arena plan P1.2 T04) it also runs the commands of the suite's mock agent:
//
//	agent serve [-slot ID] [-data DIR] [-heartbeat-ms N] [-game-uid N] [-game-gid N] [-agent ADDR] [-driver ADDR]
//	agent pipe ADDR
//	agent listening
//
// serve is the driver mode: the agent's game side without NATS, steered through the driver API on loopback, with
// the game's host and ports from GAME_HOST, GAME_PORTS and PUBLIC_PORTS (default: the container ports).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/runonflux/arena-oss/agent"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if len(os.Args) > 1 {
		err = command(ctx, os.Args[1], os.Args[2:], log)
	} else {
		err = run(ctx, log)
	}
	if err != nil && ctx.Err() == nil {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := agent.FromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("the slot's environment: %w", err)
	}
	cfg.Version, cfg.Log = version, log
	a, err := agent.New(cfg)
	if err != nil {
		return err
	}
	return a.Run(ctx)
}

func command(ctx context.Context, name string, args []string, log *slog.Logger) error {
	switch name {
	case "serve":
		return serve(ctx, args, log)
	case "pipe":
		if len(args) != 1 {
			return errors.New("usage: agent pipe <addr>")
		}
		return mockagent.Pipe(args[0], os.Stdin, os.Stdout)
	case "listening":
		s, err := mockagent.Listening("/proc/net")
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(s)
	}
	return fmt.Errorf("unknown command %q (none, serve, pipe or listening)", name)
}

func serve(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	c := agent.DriverConfig{GameHost: os.Getenv("GAME_HOST"), Log: log}
	fs.StringVar(&c.APIAddr, "agent", ":7070", "agent API address (plan P1.2 D1: 7070, not published)")
	fs.StringVar(&c.DriverAddr, "driver", "127.0.0.1:7090", "driver API address, on loopback")
	fs.StringVar(&c.GameDir, "data", "/game", "the game's volume as the agent sees it")
	fs.StringVar(&c.SlotID, "slot", "slot-driver", "slot ID")
	fs.IntVar(&c.HeartbeatMs, "heartbeat-ms", 0, "heartbeat interval asked for in the hello reply (default 5000)")
	fs.IntVar(&c.GameUID, "game-uid", 0, "the game's user, who owns .arena/")
	fs.IntVar(&c.GameGID, "game-gid", -1, "the game's group (default: the game's user)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if c.GameGID < 0 {
		c.GameGID = c.GameUID
	}
	container, err := agent.ParsePorts(os.Getenv("GAME_PORTS"))
	if err != nil {
		return fmt.Errorf("GAME_PORTS: %w", err)
	}
	public := container
	if v := os.Getenv("PUBLIC_PORTS"); v != "" {
		if public, err = agent.ParsePorts(v); err != nil {
			return fmt.Errorf("PUBLIC_PORTS: %w", err)
		}
	}
	if len(container) == 0 || len(public) != len(container) {
		return errors.New("GAME_PORTS (and PUBLIC_PORTS, when set) must list the same number of ports")
	}
	for i := range container {
		c.Ports = append(c.Ports, gameapi.Port{Public: public[i], Container: container[i]})
	}
	return agent.ServeDriver(ctx, c)
}
