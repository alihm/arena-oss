package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The agent's own behaviour against a NATS server without auth. How agentgw admits it is tested in arena
// (TestAgentgwRules, TestAgentBootstrapAndReuse).

func natsServer(t *testing.T) string {
	t.Helper()
	// AlwaysEnableNonce: nats.go signs with an nkey only when the server sends a nonce, as the agents' server does.
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: server.RANDOM_PORT, NoSigs: true, NoLog: true, AlwaysEnableNonce: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server did not start")
	}
	t.Cleanup(s.Shutdown)
	return s.ClientURL()
}

func testConfig(t *testing.T, url string) Config {
	return Config{SlotID: "s1", BootstrapToken: "token", NATSURLs: []string{url}, NodeIP: "203.0.113.10",
		GamePorts: []int{7001, 7002}, PublicPorts: []int{23411, 23412}, StateDir: t.TempDir(), Version: "test",
		AnnounceEvery: 50 * time.Millisecond, JWKSRefresh: time.Hour, RequestTimeout: time.Second, RetryWait: 100 * time.Millisecond,
		GameDir: t.TempDir(), APIAddr: "127.0.0.1:0", BeaconAddr: "127.0.0.1:0", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func run(t *testing.T, cfg Config) *Agent {
	t.Helper()
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return a
}

func env0() map[string]string {
	return map[string]string{"SLOT_ID": "s1", "BOOTSTRAP_TOKEN": "t", "NATS_URLS": "tls://a:4222, tls://b:4222",
		"FLUX_NODE_HOST_IP": "203.0.113.10", "GAME_PORTS": "7001,7002,7003,7004,7005", "PUBLIC_PORTS": "23411-23415"}
}

func TestFromEnv(t *testing.T) {
	env := env0()
	c, err := FromEnv(func(k string) string { return env[k] })
	if err != nil || c.StateDir != "/agent" || !slices.Equal(c.NATSURLs, []string{"tls://a:4222", "tls://b:4222"}) ||
		!slices.Equal(c.PublicPorts, []int{23411, 23412, 23413, 23414, 23415}) || len(c.GamePorts) != 5 ||
		c.Game.LogDir != "logs" || c.Game.DumpDir != "crash" {
		t.Errorf("%+v %v", c, err)
	}
	pinned := maps(env, "NATS_CA_SHA256", strings.Repeat("0f", 32))
	if c, err := FromEnv(func(k string) string { return pinned[k] }); err != nil || len(c.CAPin) != 32 || c.CAPin[0] != 0x0f {
		t.Errorf("NATS_CA_SHA256: %x %v", c.CAPin, err)
	}
	for env, want := range map[[2]string][2]string{
		{"/data/logs", "/game/crash"}: {"logs", "crash"}, {"/game/x/../y", "/data"}: {"y", "."}, {"rel/logs", ""}: {"rel/logs", "crash"},
	} {
		e := maps(maps(env0(), "GAME_LOG_DIR", env[0]), "GAME_DUMP_DIR", env[1])
		c, err := FromEnv(func(k string) string { return e[k] })
		if err != nil || c.Game.LogDir != want[0] || c.Game.DumpDir != want[1] {
			t.Errorf("%v: %q %q (%v), want %v", env, c.Game.LogDir, c.Game.DumpDir, err, want)
		}
	}
	for k, v := range map[string]string{"SLOT_ID": "a.b", "NATS_URLS": "", "FLUX_NODE_HOST_IP": "node", "PUBLIC_PORTS": "23411-23414",
		"GAME_PORTS": "70000", "GAME_LOG_DIR": "/etc", "GAME_DUMP_DIR": "/data/../etc", "NATS_CA_SHA256": "abc"} {
		bad := maps(env, k, v)
		if _, err := FromEnv(func(k string) string { return bad[k] }); err == nil {
			t.Errorf("%s=%q accepted", k, v)
		}
	}
}

func maps(m map[string]string, k, v string) map[string]string {
	c := map[string]string{}
	for a, b := range m {
		c[a] = b
	}
	c[k] = v
	return c
}

// TestIdentityKept: the key is made once, kept readable by the agent alone, and read back at the next start.
func TestIdentityKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	first, err := loadIdentity(dir)
	if err != nil || !first.created || !strings.HasPrefix(first.public, "U") {
		t.Fatalf("%+v %v", first, err)
	}
	st, err := os.Stat(filepath.Join(dir, keyFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("key file %v %v", st.Mode(), err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("state folder %v", st.Mode())
	}
	again, err := loadIdentity(dir)
	if err != nil || again.created || again.public != first.public {
		t.Errorf("second start: %+v %v", again, err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFile), []byte("not a seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadIdentity(dir); err == nil {
		t.Error("a broken key file was accepted")
	}
}

// TestAnnounce: the slot's ports, paired, all free, and the agent's identity, every AnnounceEvery.
func TestAnnounce(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	sub, err := nc.SubscribeSync("slot.s1.announce")
	if err != nil {
		t.Fatal(err)
	}
	run(t, testConfig(t, url))
	var got []*natsapi.Announce
	for len(got) < 3 {
		msg, err := sub.NextMsg(5 * time.Second)
		if err != nil {
			t.Fatalf("after %d announces: %v", len(got), err)
		}
		var a natsapi.Announce
		if err := proto.Unmarshal(msg.Data, &a); err != nil {
			t.Fatal(err)
		}
		got = append(got, &a)
	}
	a := got[0]
	if a.SlotId != "s1" || a.NodeIp != "203.0.113.10" || a.AgentVersion != "test" || len(a.Ports) != 2 ||
		a.Ports[1].PublicPort != 23412 || a.Ports[1].ContainerPort != 7002 || !slices.Equal(a.FreePorts, []uint32{23411, 23412}) {
		t.Errorf("announce %v", a)
	}
	if gap := got[2].SentAt.AsTime().Sub(got[1].SentAt.AsTime()); gap < 25*time.Millisecond || gap > time.Second {
		t.Errorf("announces %s apart, want about 50ms", gap)
	}
}

// TestJoinTokenKeys: the agent asks for the JWKS on its own subject, with replies under its own inbox prefix (its
// credentials allow nothing else), and asks again for a kid it does not have.
func TestJoinTokenKeys(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	var asked atomic.Int32
	var badReply atomic.Value
	keys := atomic.Value{}
	keys.Store(`{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"k1","x":"AA"}]}`)
	if _, err := nc.Subscribe("slot.s1.jwks", func(m *nats.Msg) {
		asked.Add(1)
		if !strings.HasPrefix(m.Reply, "slot.s1.inbox.") {
			badReply.Store(m.Reply)
		}
		_ = m.Respond([]byte(keys.Load().(string)))
	}); err != nil {
		t.Fatal(err)
	}
	a := run(t, testConfig(t, url))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var k json.RawMessage
	for k == nil && ctx.Err() == nil {
		k, _ = a.Key(ctx, "k1")
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(string(k), `"kid":"k1"`) {
		t.Fatalf("k1: %s", k)
	}
	if r := badReply.Load(); r != nil {
		t.Errorf("reply subject %v is outside slot.s1.>", r)
	}
	keys.Store(`{"keys":[{"kid":"k1"},{"kid":"k2"}]}`)
	time.Sleep(150 * time.Millisecond) // past RetryWait since the last fetch
	before := asked.Load()
	if _, ok := a.Key(ctx, "k2"); !ok || asked.Load() != before+1 {
		t.Errorf("k2 found %v after %d more requests", ok, asked.Load()-before)
	}
	if _, ok := a.Key(ctx, "k3"); ok || asked.Load() != before+1 {
		t.Errorf("an unknown kid asked again within RetryWait (%d requests)", asked.Load()-before)
	}
}
