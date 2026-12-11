package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

// Config is what the agent runs with. FromEnv fills it from the slot's environment (Architecture › The agent,
// step 1); the times are the defaults of settings that arrive over NATS later (arena plan P1.2 D5, T05).
type Config struct {
	// SlotID is the slot's ID (SLOT_ID). It names the agent's NATS connection and its subjects.
	SlotID string
	// BootstrapToken is exchanged once for the slot's NATS access (BOOTSTRAP_TOKEN).
	BootstrapToken string
	// NATSURLs are the agents' NATS servers, tried in turn (NATS_URLS, comma-separated).
	NATSURLs []string
	// NodeIP is the node's IP (FLUX_NODE_HOST_IP, set by FluxOS).
	NodeIP string
	// GamePorts are the game's container ports and PublicPorts the public ports they map to, in the same order
	// (GAME_PORTS and PUBLIC_PORTS).
	GamePorts, PublicPorts []int
	// StateDir is the agent's own volume (/agent), which the game never sees: the agent's key lives there.
	StateDir string
	// Version is the agent's version, announced.
	Version string

	// AnnounceEvery is the announce interval (default 5 s).
	AnnounceEvery time.Duration
	// JWKSRefresh is how often the join-token keys are fetched again (default 10 min).
	JWKSRefresh time.Duration
	// RequestTimeout bounds one NATS request (default 2 s).
	RequestTimeout time.Duration
	// RetryWait is the wait between attempts to reach NATS (default 2 s).
	RetryWait time.Duration
	// Dialer, when set, opens the agent's connections (tests send a PROXY protocol header with it).
	Dialer nats.CustomDialer
	Log    *slog.Logger
}

// FromEnv reads the slot's environment through getenv (os.Getenv).
func FromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		SlotID: getenv("SLOT_ID"), BootstrapToken: getenv("BOOTSTRAP_TOKEN"), NodeIP: getenv("FLUX_NODE_HOST_IP"),
		StateDir: "/agent",
	}
	if v := getenv("AGENT_STATE_DIR"); v != "" {
		c.StateDir = v
	}
	for u := range strings.SplitSeq(getenv("NATS_URLS"), ",") {
		if u = strings.TrimSpace(u); u != "" {
			c.NATSURLs = append(c.NATSURLs, u)
		}
	}
	var err error
	if c.GamePorts, err = ParsePorts(getenv("GAME_PORTS")); err != nil {
		return c, fmt.Errorf("GAME_PORTS: %w", err)
	}
	if c.PublicPorts, err = ParsePorts(getenv("PUBLIC_PORTS")); err != nil {
		return c, fmt.Errorf("PUBLIC_PORTS: %w", err)
	}
	return c, c.check()
}

// ParsePorts reads a port list: "7001,7002", a range "23411-23415", or both mixed.
func ParsePorts(s string) ([]int, error) {
	var ports []int
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(part, "-")
		first, err := port(lo)
		if err != nil {
			return nil, err
		}
		last := first
		if isRange {
			if last, err = port(hi); err != nil {
				return nil, err
			}
		}
		if last < first {
			return nil, fmt.Errorf("%q: the range ends before it starts", part)
		}
		for p := first; p <= last; p++ {
			ports = append(ports, p)
		}
	}
	return ports, nil
}

func port(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%q is not a port", s)
	}
	return n, nil
}

// check reports what is missing or inconsistent.
func (c Config) check() error {
	var errs []error
	if c.SlotID == "" || strings.ContainsAny(c.SlotID, ".*> \t") {
		errs = append(errs, fmt.Errorf("SLOT_ID %q is not a slot ID", c.SlotID))
	}
	if len(c.NATSURLs) == 0 {
		errs = append(errs, errors.New("NATS_URLS is empty"))
	}
	if ip := net.ParseIP(c.NodeIP); ip == nil {
		errs = append(errs, fmt.Errorf("FLUX_NODE_HOST_IP %q is not an IP", c.NodeIP))
	}
	if len(c.GamePorts) == 0 || len(c.GamePorts) != len(c.PublicPorts) {
		errs = append(errs, fmt.Errorf("GAME_PORTS has %d ports and PUBLIC_PORTS %d: they pair up one to one", len(c.GamePorts), len(c.PublicPorts)))
	}
	if c.StateDir == "" {
		errs = append(errs, errors.New("no state folder"))
	}
	return errors.Join(errs...)
}

func (c *Config) defaults() {
	if c.AnnounceEvery == 0 {
		c.AnnounceEvery = 5 * time.Second
	}
	if c.JWKSRefresh == 0 {
		c.JWKSRefresh = 10 * time.Minute
	}
	if c.RequestTimeout == 0 {
		c.RequestTimeout = 2 * time.Second
	}
	if c.RetryWait == 0 {
		c.RetryWait = 2 * time.Second
	}
	if c.Version == "" {
		c.Version = "dev"
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}
