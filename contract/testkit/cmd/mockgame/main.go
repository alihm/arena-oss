// Command mockgame runs the mock game (contract/testkit/mockgame) as a container image, for the conformance suite's
// own tests (arena plan P1.2 T02). Like a game in a slot it reads AGENT_URL (else FLUX_APP_NAME) and SLOT_SECRET, and
// its volume is /data. The rest comes from the environment:
//
//	MOCKGAME_LEVEL           contract level, 0 to 3 (default 1)
//	MOCKGAME_PORTS           container ports, comma-separated, each with an optional /transport (mockwire: udp, tcp,
//	                         ws, quic, webtransport; default echo), e.g. 7001/quic,7002/ws (default 7001)
//	MOCKGAME_JOINS           simulated (default) or clients: players join by connecting (contract/testkit/mockclient)
//	MOCKGAME_MATCH_DURATION  a match's length unless maxDurationS is shorter (default 10s)
//	MOCKGAME_MISBEHAVE       mockgame.Misbehaviour fields, comma-separated: a flag by name, a duration as Name=10s
//
// It exits with the game's exit code.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

func main() {
	cfg, err := config()
	if err != nil {
		fmt.Fprintln(os.Stderr, "mockgame:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	g, err := mockgame.New(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mockgame:", err)
		os.Exit(2)
	}
	code, err := g.Run(ctx)
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "mockgame:", err)
	}
	os.Exit(code)
}

func config() (mockgame.Config, error) {
	cfg := mockgame.Config{Level: 1, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	if v := os.Getenv("MOCKGAME_LEVEL"); v != "" {
		l, err := strconv.Atoi(v)
		if err != nil {
			return cfg, fmt.Errorf("MOCKGAME_LEVEL: %w", err)
		}
		cfg.Level = l
	}
	if v := os.Getenv("MOCKGAME_PORTS"); v != "" {
		cfg.Transports = map[int]string{}
		for p := range strings.SplitSeq(v, ",") {
			port, transport, _ := strings.Cut(strings.TrimSpace(p), "/")
			n, err := strconv.Atoi(port)
			if err != nil {
				return cfg, fmt.Errorf("MOCKGAME_PORTS: %w", err)
			}
			cfg.Ports = append(cfg.Ports, n)
			if transport != "" {
				cfg.Transports[n] = transport
			}
		}
	}
	cfg.Joins = os.Getenv("MOCKGAME_JOINS")
	if v := os.Getenv("MOCKGAME_MATCH_DURATION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return cfg, fmt.Errorf("MOCKGAME_MATCH_DURATION: %w", err)
		}
		cfg.MatchDuration = d
	}
	err := misbehave(&cfg.Misbehave, os.Getenv("MOCKGAME_MISBEHAVE"))
	return cfg, err
}

// misbehave sets the Misbehaviour fields named in spec: "NoConfirm,ConfirmDelay=5s".
func misbehave(m *mockgame.Misbehaviour, spec string) error {
	v := reflect.ValueOf(m).Elem()
	for item := range strings.SplitSeq(spec, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		name, value, hasValue := strings.Cut(item, "=")
		f := v.FieldByName(name)
		if !f.IsValid() {
			return fmt.Errorf("MOCKGAME_MISBEHAVE: no misbehaviour %q", name)
		}
		switch {
		case f.Kind() == reflect.Bool && !hasValue:
			f.SetBool(true)
		case f.Type() == reflect.TypeFor[time.Duration]() && hasValue:
			d, err := time.ParseDuration(value)
			if err != nil {
				return fmt.Errorf("MOCKGAME_MISBEHAVE %s: %w", name, err)
			}
			f.SetInt(int64(d))
		default:
			return fmt.Errorf("MOCKGAME_MISBEHAVE: %q takes %s", name, f.Type())
		}
	}
	return nil
}
