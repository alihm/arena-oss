package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/conformance"
)

// TestPassesConformance is T07's done-when: the echo game, as an image, passes the conformance suite at level 1 with
// its test client, on one port and on five. The images are built here, FROM scratch, running as a non-root user as
// the published sample does; the suite's times are scaled down.
func TestPassesConformance(t *testing.T) {
	images := buildImages(t)
	for _, ports := range []int{1, 5} {
		t.Run(fmt.Sprintf("%d-ports", ports), func(t *testing.T) {
			t.Parallel()
			o := conformance.Options{
				Image: images["game"], AgentImage: images["agent"], ClientImage: images["client"],
				PortsWithin: 20 * time.Second, HelloWithin: 5 * time.Second, Heartbeat: time.Second, HeartbeatSlack: 400 * time.Millisecond,
				ConfirmWithin: 3 * time.Second, ControlWithin: 2 * time.Second, MatchLength: 10 * time.Second, // room for the test clients' start (item 4) ExitWithin: 5 * time.Second,
			}
			for p := firstPort; p < firstPort+ports; p++ {
				o.Ports = append(o.Ports, conformance.Port{Number: p, Protocol: conformance.UDP})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			r, err := conformance.Run(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			t.Log("\n" + r.String())
			if !r.Passed() || r.Level != 1 {
				t.Errorf("level %d, passed %v; want level 1 with every check passed", r.Level, r.Passed())
			}
		})
	}
}

// buildImages builds the echo game, its client and the mock agent for Linux into images FROM scratch.
func buildImages(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	images := map[string]string{"game": "arena-oss-test/echo-game:dev", "client": "arena-oss-test/echo-client:dev", "agent": "arena-oss-test/mockagent:echo-game"}
	sources := map[string]string{"game": ".", "client": "./client", "agent": "../../contract/testkit/cmd/mockagent"}
	binaries := map[string]string{"game": "echo-game", "client": "echo-client", "agent": "mockagent"} // the suite runs /mockagent
	users := map[string]string{"game": "USER 65532:65532\n", "client": "USER 65532:65532\n"}
	for name, src := range sources {
		build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, name, binaries[name]), src)
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v: %s", src, err, out)
		}
		bin := binaries[name]
		df := "FROM scratch\nCOPY " + bin + " /" + bin + "\n" + users[name] + "ENTRYPOINT [\"/" + bin + "\"]\n"
		if err := os.WriteFile(filepath.Join(dir, name, "Dockerfile"), []byte(df), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("docker", "build", "-q", "-t", images[name], filepath.Join(dir, name)).CombinedOutput(); err != nil {
			t.Fatalf("docker build %s: %v: %s", images[name], err, out)
		}
	}
	return images
}
