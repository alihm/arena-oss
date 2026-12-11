// Command agent is the FluxArena agent, the entrypoint of the agent container that runs beside every game server
// (Architecture › The agent; package agent). It reads the slot from its environment: SLOT_ID, BOOTSTRAP_TOKEN,
// NATS_URLS, GAME_PORTS, PUBLIC_PORTS, and FLUX_NODE_HOST_IP, which FluxOS sets; AGENT_STATE_DIR moves its state
// folder from /agent.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/runonflux/arena-oss/agent"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := agent.FromEnv(os.Getenv)
	if err != nil {
		log.Error("agent: the slot's environment", "err", err)
		os.Exit(2)
	}
	cfg.Version, cfg.Log = version, log
	a, err := agent.New(cfg)
	if err != nil {
		log.Error("agent", "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Run(ctx); err != nil && ctx.Err() == nil {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}
