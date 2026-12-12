package agent

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/natsapi"
)

// TestSecretsOverNATS (arena plan P1.3 T03, D14, D17): when the slot config names a secrets version the agent does
// not hold, it fetches slot.<id>.secrets and writes the slot secret (64 hex characters), the certificate and the key
// to .arena/ (0600, the game's user); at fleet's day-10 rotation, told by config_changed, it adds cert.next.pem and
// key.next.pem, and removes them once the next pair became the current one.
func TestSecretsOverNATS(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i)
	}
	var mu sync.Mutex
	current := &natsapi.SlotSecrets{Version: "v1", SlotSecret: secret, CertPem: "CERT 1", KeyPem: "KEY 1", CertSha256: "aa"}
	asked := 0
	if _, err := nc.Subscribe("slot.s1.config", func(m *nats.Msg) {
		mu.Lock()
		defer mu.Unlock()
		b, _ := proto.Marshal(&natsapi.SlotConfig{Version: "c-" + current.GetVersion(), Recycle: natsapi.SlotConfig_RECYCLE_RESET,
			GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid()), SecretsVersion: current.GetVersion()}) //nolint:gosec // uid and gid
		_ = m.Respond(b)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Subscribe("slot.s1.secrets", func(m *nats.Msg) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		b, _ := proto.Marshal(current)
		_ = m.Respond(b)
	}); err != nil {
		t.Fatal(err)
	}
	_ = nc.Flush()
	cfg := testConfig(t, url)
	run(t, cfg)
	file := func(name string) string { return filepath.Join(cfg.GameDir, ".arena", name) }
	wait := func(name, want string) {
		t.Helper()
		var got []byte
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got, err = os.ReadFile(file(name)); err == nil && string(got) == want {
				fi, _ := os.Stat(file(name))
				if fi.Mode().Perm() != 0o600 {
					t.Errorf("%s has mode %v", name, fi.Mode().Perm())
				}
				return
			}
		}
		t.Fatalf("%s is %q (%v), want %q", name, got, err, want)
	}
	wait("secret", hex.EncodeToString(secret))
	wait("tls/cert.pem", "CERT 1")
	wait("tls/key.pem", "KEY 1")
	if _, err := os.Stat(file("tls/cert.next.pem")); !os.IsNotExist(err) {
		t.Errorf("a next certificate before the rotation: %v", err)
	}
	change := func(s *natsapi.SlotSecrets) {
		t.Helper()
		mu.Lock()
		current = s
		mu.Unlock()
		b, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_ConfigChanged_{ConfigChanged: &natsapi.Control_ConfigChanged{}}})
		if _, err := nc.Request("slot.s1.control", b, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	// Day 10: the next pair.
	change(&natsapi.SlotSecrets{Version: "v2", SlotSecret: secret, CertPem: "CERT 1", KeyPem: "KEY 1", CertSha256: "aa",
		NextCertPem: "CERT 2", NextKeyPem: "KEY 2", NextCertSha256: "bb"})
	wait("tls/cert.next.pem", "CERT 2")
	wait("tls/key.next.pem", "KEY 2")
	// Day 13: the next pair is the current one.
	change(&natsapi.SlotSecrets{Version: "v3", SlotSecret: secret, CertPem: "CERT 2", KeyPem: "KEY 2", CertSha256: "bb"})
	wait("tls/cert.pem", "CERT 2")
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(file("tls/cert.next.pem")); os.IsNotExist(err) {
			break
		}
	}
	if _, err := os.Stat(file("tls/cert.next.pem")); !os.IsNotExist(err) {
		t.Errorf("cert.next.pem kept after the promotion: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 3 {
		t.Errorf("the secrets were fetched %d times, want once per version", asked)
	}
}
