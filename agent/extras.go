package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/beacon"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The agent's extras (arena plan P1.2 T05): its own settings from the slot config, applied at once (D5, D27); the
// staging-only debug.exit command (D4, D28); the game's logs and crash dumps on slot.<id>.logs (D26), with the
// agent's own log lines among them; the beacon; and the node's CPU steal on node.metric.<nodeId>.

// The subjects of the extras (arena's api/nats/subjects.yaml).
const (
	logsSubject   = "slot.%s.logs"
	metricSubject = "node.metric.%s"
)

// errDebugExit ends Run when debug.exit is accepted.
var errDebugExit = errors.New("debug.exit")

// tunables are the agent's own settings in force: the Config's values overlaid with the slot config's.
type tunables struct {
	announce, jwksRefresh, stealEvery time.Duration
	beaconRate, beaconBurst           int
	debugCommands                     bool
}

func (c *Config) tunables() tunables {
	return tunables{announce: c.AnnounceEvery, jwksRefresh: c.JWKSRefresh, stealEvery: c.StealEvery,
		beaconRate: c.BeaconRate, beaconBurst: c.BeaconBurst}
}

func (t tunables) with(st *natsapi.AgentSettings) tunables {
	if st == nil {
		return t
	}
	gameapi.Duration(&t.announce, st.GetAnnounce())
	gameapi.Duration(&t.jwksRefresh, st.GetJwksRefresh())
	gameapi.Duration(&t.stealEvery, st.GetStealEvery())
	gameapi.Count(&t.beaconRate, st.BeaconRate)
	gameapi.Count(&t.beaconBurst, st.BeaconBurst)
	t.debugCommands = st.GetDebugCommands()
	return t
}

// settings are the agent's tunables in force.
func (a *Agent) settings() tunables {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tun
}

// applySettings puts the slot config's agent settings in force and wakes the loops that wait on them.
func (a *Agent) applySettings(st *natsapi.AgentSettings) {
	a.mu.Lock()
	a.tun = a.cfg.tunables().with(st)
	a.mu.Unlock()
	a.poke()
}

// debugExit answers debug.exit: with debug commands on, the agent exits with code 0 once it has replied, and FluxOS
// starts it again with its kept key (plan P1.2 D4, T10 b).
func (a *Agent) debugExit() error {
	if !a.settings().debugCommands {
		return errors.New("debug commands are off (setting debug.commands)")
	}
	a.cfg.Log.Warn("exiting on debug.exit")
	a.mu.Lock()
	stop := a.stop
	a.mu.Unlock()
	if stop != nil {
		time.AfterFunc(a.cfg.RequestTimeout/10, func() { stop(errDebugExit) }) // after the reply is out
	}
	return nil
}

// publishLogs sends a batch of log lines and crash dumps on slot.<id>.logs; before NATS is reached it is lost.
func (a *Agent) publishLogs(b *natsapi.LogBatch) {
	a.mu.Lock()
	nc := a.nc
	a.mu.Unlock()
	if nc == nil {
		return
	}
	m, err := proto.Marshal(b)
	if err == nil {
		err = nc.Publish(fmt.Sprintf(logsSubject, a.cfg.SlotID), m)
	}
	if err != nil {
		a.base.Warn("logs not sent", "err", err) // not through the tee, which would queue this line again
	}
}

// serveBeacon runs the beacon until ctx ends, with the limits in force.
func (a *Agent) serveBeacon(ctx context.Context) error {
	if a.cfg.BeaconAddr == "off" {
		return nil
	}
	b, err := beacon.Listen(a.cfg.BeaconAddr, func() (int, int) {
		t := a.settings()
		return t.beaconRate, t.beaconBurst
	})
	if err != nil {
		return fmt.Errorf("beacon: %w", err)
	}
	a.mu.Lock()
	a.beacon = b
	a.mu.Unlock()
	go func() { _ = b.Serve(ctx) }()
	return nil
}

// reportSteal publishes the node's CPU steal every StealEvery, measured over the interval since the last sample.
func (a *Agent) reportSteal(ctx context.Context, nc *nats.Conn) {
	subject := fmt.Sprintf(metricSubject, strings.ReplaceAll(a.cfg.NodeIP, ".", "-"))
	prev, err := readStat(a.cfg.ProcStat)
	if err != nil {
		a.cfg.Log.Warn("CPU steal is not reported", "err", err)
		return
	}
	at := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(a.settings().stealEvery):
		}
		cur, err := readStat(a.cfg.ProcStat)
		if err != nil {
			a.cfg.Log.Warn("CPU steal", "err", err)
			continue
		}
		now := time.Now()
		pct := 0.0
		if total := cur.total - prev.total; cur.total > prev.total {
			pct = float64(cur.steal-min(prev.steal, cur.steal)) / float64(total) * 100
		}
		b, err := proto.Marshal(&natsapi.NodeSample{NodeIp: a.cfg.NodeIP, SlotId: a.cfg.SlotID, StealPercent: pct,
			Window: durationpb.New(now.Sub(at)), At: timestamppb.New(now)})
		if err == nil {
			err = nc.Publish(subject, b)
		}
		if err != nil {
			a.cfg.Log.Warn("CPU steal not sent", "err", err)
		}
		prev, at = cur, now
	}
}

// cpuTimes are the first line of /proc/stat: all CPU time and the steal part of it, in clock ticks.
type cpuTimes struct{ total, steal uint64 }

// readStat reads the "cpu" line of /proc/stat: user nice system idle iowait irq softirq steal guest guest_nice. The
// total counts the first eight, since guest time is already in user time (proc(5)).
func readStat(name string) (cpuTimes, error) {
	f, err := os.Open(name)
	if err != nil {
		return cpuTimes{}, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 9 || fields[0] != "cpu" { // "cpu" and its first eight counters
			continue
		}
		var t cpuTimes
		for i, v := range fields[1:9] {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return cpuTimes{}, fmt.Errorf("%s: %w", name, err)
			}
			t.total += n
			if i == 7 { // steal is the eighth counter
				t.steal = n
			}
		}
		return t, nil
	}
	return cpuTimes{}, fmt.Errorf("%s: no cpu line", name)
}

// tee is the agent's log handler: every record goes to the agent's own log, and those at info and above also to
// slot.<id>.logs as source "agent", so the slot's log holds what the agent saw.
type tee struct {
	next  slog.Handler
	a     *Agent
	attrs string
	group string
}

func (t *tee) Enabled(ctx context.Context, l slog.Level) bool { return t.next.Enabled(ctx, l) }

func (t *tee) Handle(ctx context.Context, r slog.Record) error {
	if slot := t.a.slot; slot != nil && r.Level >= slog.LevelInfo {
		var sb strings.Builder
		sb.WriteString(r.Message)
		sb.WriteString(t.attrs)
		r.Attrs(func(at slog.Attr) bool {
			sb.WriteString(" " + t.group + at.String())
			return true
		})
		slot.AddLog(r.Time, gameapi.SourceAgent, strings.ToLower(r.Level.String()), sb.String())
	}
	return t.next.Handle(ctx, r)
}

func (t *tee) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *t
	c.next = t.next.WithAttrs(attrs)
	for _, at := range attrs {
		c.attrs += " " + t.group + at.String()
	}
	return &c
}

func (t *tee) WithGroup(name string) slog.Handler {
	c := *t
	c.next, c.group = t.next.WithGroup(name), t.group+name+"."
	return &c
}

// BeaconAddr is the beacon's address once Run started it, or nil.
func (a *Agent) BeaconAddr() net.Addr {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.beacon == nil {
		return nil
	}
	return a.beacon.Addr()
}
