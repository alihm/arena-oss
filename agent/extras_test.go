package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// fleet answers slot.s1.config with the config current holds.
func fleet(t *testing.T, nc *nats.Conn, current *atomic.Pointer[natsapi.SlotConfig]) {
	t.Helper()
	if _, err := nc.Subscribe("slot.s1.config", func(m *nats.Msg) {
		b, _ := proto.Marshal(current.Load())
		_ = m.Respond(b)
	}); err != nil {
		t.Fatal(err)
	}
}

func slotConfig(version string, st *natsapi.AgentSettings) *natsapi.SlotConfig {
	return &natsapi.SlotConfig{Version: version, GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), Settings: st} //nolint:gosec // uid, gid
}

func control(t *testing.T, nc *nats.Conn, c *natsapi.Control) string {
	t.Helper()
	b, _ := proto.Marshal(c)
	m, err := nc.Request("slot.s1.control", b, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var r natsapi.ControlReply
	if err := proto.Unmarshal(m.Data, &r); err != nil {
		t.Fatal(err)
	}
	return r.GetError()
}

// announcesIn counts the announces carrying version within d.
func announcesIn(t *testing.T, sub *nats.Subscription, version string, d time.Duration) int {
	t.Helper()
	n := 0
	for end := time.Now().Add(d); time.Now().Before(end); {
		m, err := sub.NextMsg(time.Until(end))
		if err != nil {
			break
		}
		var a natsapi.Announce
		if proto.Unmarshal(m.Data, &a) == nil && a.GetGame().GetConfigVersion() == version {
			n++
		}
	}
	return n
}

// TestAgentSettingsLive (plan P1.2 T05, D27): a new slot config's settings apply without a restart, after
// config_changed: the announce interval changes at once, and debug.exit, refused while debug commands are off,
// stops the agent once they are on (D28).
func TestAgentSettingsLive(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	var current atomic.Pointer[natsapi.SlotConfig]
	current.Store(slotConfig("v1", &natsapi.AgentSettings{Announce: durationpb.New(time.Hour)}))
	fleet(t, nc, &current)
	announces, _ := nc.SubscribeSync("slot.s1.announce")
	_ = nc.Flush()

	cfg := testConfig(t, url)
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for announcesIn(t, announces, "v1", 100*time.Millisecond) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no announce with config v1")
		}
	}
	if n := announcesIn(t, announces, "v1", 500*time.Millisecond); n > 1 {
		t.Errorf("%d announces in 500 ms with a one-hour interval", n)
	}
	if e := control(t, nc, &natsapi.Control{Command: &natsapi.Control_DebugExit_{DebugExit: &natsapi.Control_DebugExit{}}}); e == "" {
		t.Error("debug.exit accepted while debug commands are off")
	}

	on := true
	current.Store(slotConfig("v2", &natsapi.AgentSettings{Announce: durationpb.New(50 * time.Millisecond), DebugCommands: &on}))
	if e := control(t, nc, &natsapi.Control{Command: &natsapi.Control_ConfigChanged_{ConfigChanged: &natsapi.Control_ConfigChanged{}}}); e != "" {
		t.Fatal(e)
	}
	if n := announcesIn(t, announces, "v2", time.Second); n < 5 {
		t.Errorf("%d announces in 1 s with a 50 ms interval", n)
	}
	if e := control(t, nc, &natsapi.Control{Command: &natsapi.Control_DebugExit_{DebugExit: &natsapi.Control_DebugExit{}}}); e != "" {
		t.Fatalf("debug.exit refused with debug commands on: %s", e)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run after debug.exit: %v, want nil (exit code 0)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not stop on debug.exit")
	}
}

// TestLogsAndSteal (plan P1.2 T05, D26): the game's log lines and the agent's own reach slot.<id>.logs, and the
// node's CPU steal reaches node.metric.<nodeId>, from a /proc/stat whose counters moved.
func TestLogsAndSteal(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	var current atomic.Pointer[natsapi.SlotConfig]
	current.Store(slotConfig("v1", nil))
	fleet(t, nc, &current)
	logs, _ := nc.SubscribeSync("slot.s1.logs")
	samples, _ := nc.SubscribeSync("node.metric.203-0-113-10")
	_ = nc.Flush()

	cfg := testConfig(t, url)
	stat := filepath.Join(t.TempDir(), "stat")
	writeStat := func(user, steal int) { // guest and guest_nice (the last two) are not counted again
		line := "cpu  " + strconv.Itoa(user) + " 0 100 700 0 0 0 " + strconv.Itoa(steal) + " 50 50\ncpu0 1 2 3 4 5 6 7 8 9 10\n"
		if err := os.WriteFile(stat, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeStat(100, 0)
	cfg.ProcStat, cfg.StealEvery = stat, 100*time.Millisecond
	cfg.Game.LogFlush = 50 * time.Millisecond
	if err := os.MkdirAll(filepath.Join(cfg.GameDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, cfg)

	if _, err := samples.NextMsg(5 * time.Second); err != nil { // the first sample: nothing moved yet
		t.Fatalf("no CPU steal sample: %v", err)
	}
	writeStat(1000, 100) // 1000 more ticks since the last sample, 100 of them stolen
	var s natsapi.NodeSample
	for deadline := time.Now().Add(5 * time.Second); s.GetStealPercent() == 0 && time.Now().Before(deadline); {
		if m, err := samples.NextMsg(time.Second); err == nil {
			_ = proto.Unmarshal(m.Data, &s)
		}
	}
	if s.GetNodeIp() != "203.0.113.10" || s.GetSlotId() != "s1" || s.GetStealPercent() < 9 || s.GetStealPercent() > 11 ||
		s.GetWindow().AsDuration() <= 0 {
		t.Errorf("sample %v, want about 10%% steal", &s)
	}

	time.Sleep(100 * time.Millisecond) // the first look at the log folder
	if err := os.WriteFile(filepath.Join(cfg.GameDir, "logs", "game.log"), []byte("hello from the game\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var fromGame, fromAgent bool
	for deadline := time.Now().Add(5 * time.Second); (!fromGame || !fromAgent) && time.Now().Before(deadline); {
		m, err := logs.NextMsg(time.Second)
		if err != nil {
			continue
		}
		var b natsapi.LogBatch
		if err := proto.Unmarshal(m.Data, &b); err != nil || b.GetSlotId() != "s1" {
			t.Fatalf("batch %v (%v)", &b, err)
		}
		for _, l := range b.GetLines() {
			fromGame = fromGame || (l.GetSource() == "file:game.log" && l.GetText() == "hello from the game")
			fromAgent = fromAgent || (l.GetSource() == "agent" && strings.Contains(l.GetText(), "slot config applied"))
		}
	}
	if !fromGame || !fromAgent {
		t.Errorf("lines from the game %v, from the agent %v", fromGame, fromAgent)
	}
}
