// Package conformance is the Arena Contract's conformance suite for levels 0 and 1 (FluxArena Architecture ›
// Conformance and certification, items 1–5, 8 and 9; arena plan P1.2 T02, D11–D13). Run starts a game image the way a
// Flux slot runs it: as container flux<component>_<app> on the app's own network fluxDockerNetwork_<app>, beside a
// mock agent in its own container fluxagent_<app> (contract/testkit/mockagent, image images/mockagent), sharing one
// volume (/data for the game, /game for the agent). The suite steers the mock agent through `docker exec`, plays
// matches, and reports each check and the level the game is certified for.
package conformance

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// MaxLevel is the highest level this suite certifies: levels 2 and 3 also need items 6 and 7, which arrive with the
// control API's levels (Phase 4 and 6).
const MaxLevel = 1

// Options configures a run. Image and AgentImage are required; zero values take the defaults named on each field.
// The times are the contract's (Architecture › Game server contract) unless marked as the suite's own (D12).
type Options struct {
	// Image is the game image to check.
	Image string
	// Ports are the container ports its build declares (default 7001, plan P1.2 D1).
	Ports []int
	// Env is the build's own environment variables, KEY=VALUE (Architecture › Game configuration and secrets).
	Env []string
	// AgentImage is the mock agent's image (images/mockagent).
	AgentImage string
	// Docker is the docker command (default "docker").
	Docker string
	// App is the app name the containers and network are named after (default "ct" and 8 random hex digits).
	App string
	// Log receives a line per step (default: discarded).
	Log io.Writer

	// PortsWithin is how soon after starting every port must listen on 0.0.0.0 (default 60 s, item 1).
	PortsWithin time.Duration
	// HelloWithin is how long the suite waits for hello before running the game at level 0 (default 60 s).
	HelloWithin time.Duration
	// Heartbeat is the interval the mock agent asks for, HeartbeatSlack how far off a heartbeat may be (default 5 s
	// and 1 s, item 3), and MinHeartbeats how many must arrive (default 3, the suite's own).
	Heartbeat      time.Duration
	HeartbeatSlack time.Duration
	MinHeartbeats  int
	// ConfirmWithin is how soon a game must confirm an allocation (default 30 s, item 3); the suite also gives a
	// game this long to take its next match after a reset (item 8).
	ConfirmWithin time.Duration
	// ControlWithin is how soon a control call must be answered (default 5 s, item 5); port probes get as long.
	ControlWithin time.Duration
	// MatchLength is the maxDurationS of each match the suite hands out (default 30 s, the suite's own).
	MatchLength time.Duration
	// ExitWithin is how soon a level 0 game must exit after its match ends, or after `restart` with "now" (default
	// 30 s, the suite's own).
	ExitWithin time.Duration
}

func (o *Options) defaults() error {
	if o.Image == "" || o.AgentImage == "" {
		return errors.New("conformance: Image and AgentImage are required")
	}
	if len(o.Ports) == 0 {
		o.Ports = []int{7001}
	}
	if o.Docker == "" {
		o.Docker = "docker"
	}
	if o.App == "" {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		o.App = "ct" + hex.EncodeToString(b)
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&o.PortsWithin, 60*time.Second)
	def(&o.HelloWithin, 60*time.Second)
	def(&o.Heartbeat, 5*time.Second)
	def(&o.HeartbeatSlack, time.Second)
	def(&o.ConfirmWithin, 30*time.Second)
	def(&o.ControlWithin, 5*time.Second)
	def(&o.MatchLength, 30*time.Second)
	def(&o.ExitWithin, 30*time.Second)
	if o.MinHeartbeats == 0 {
		o.MinHeartbeats = 3
	}
	if o.MatchLength < time.Second {
		return errors.New("conformance: MatchLength is sent as whole seconds and must be at least 1 s")
	}
	return nil
}

// Status is a check's outcome.
type Status string

// A check passes, fails, or is not run because the game never gave the suite what it needs to observe (D13).
const (
	Pass   Status = "pass"
	Fail   Status = "fail"
	NotRun Status = "not run"
)

// Check is one check of a conformance item.
type Check struct {
	Item   int    `json:"item"`   // the item of Architecture › Conformance and certification
	Name   string `json:"name"`   // short, unique in a report
	What   string `json:"what"`   // what it checks
	Status Status `json:"status"` // its outcome
	Detail string `json:"detail"` // what the suite saw
}

// Report is the outcome of a run.
type Report struct {
	Image    string  `json:"image"`
	Declared int     `json:"declared"` // the level in hello; 0 without one
	Accepted int     `json:"accepted"` // the level the agent accepted from hello
	Level    int     `json:"level"`    // the certified level: Accepted, at most MaxLevel, when every check passed; else -1
	Checks   []Check `json:"checks"`
	GameLog  string  `json:"gameLog,omitempty"` // the game's last log lines, when a check did not pass
}

// Passed reports whether every check passed.
func (r *Report) Passed() bool {
	for _, c := range r.Checks {
		if c.Status != Pass {
			return false
		}
	}
	return true
}

func (r *Report) add(item int, name, what string, s Status, detail string, args ...any) {
	r.Checks = append(r.Checks, Check{Item: item, Name: name, What: what, Status: s, Detail: fmt.Sprintf(detail, args...)})
}

// String is the report as text, one line per check.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: hello level %d, accepted level %d\n", r.Image, r.Declared, r.Accepted)
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "  %-7s item %d %-14s %s: %s\n", c.Status, c.Item, c.Name, c.What, c.Detail)
	}
	switch {
	case r.Level >= 0 && r.Accepted > MaxLevel:
		fmt.Fprintf(&b, "passes level %d (this suite certifies up to level %d)\n", r.Level, MaxLevel)
	case r.Level >= 0:
		fmt.Fprintf(&b, "passes level %d\n", r.Level)
	default:
		fmt.Fprintf(&b, "does not pass: %d check(s) failed or could not run\n", len(r.Checks)-r.passed())
	}
	if r.GameLog != "" {
		fmt.Fprintf(&b, "the game's last log lines:\n%s\n", r.GameLog)
	}
	return b.String()
}

func (r *Report) passed() int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == Pass {
			n++
		}
	}
	return n
}

func round(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }
