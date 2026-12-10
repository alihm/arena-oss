package conformance

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// The suite's own tests (plan P1.2 T02's done-when): the mock game passes at levels 0 and 1, and each scripted
// misbehaviour fails the check of the conformance item it breaks, and no other. They run the real suite against
// images built from contract/testkit/cmd, on the host's Docker, with the contract's times scaled down.

const (
	agentImage = "arena-oss-test/mockagent:dev"
	gameImage  = "arena-oss-test/mockgame:dev"
)

var (
	buildOnce sync.Once
	buildErr  error
)

// images builds the mock agent and mock game binaries for Linux and puts each in an image FROM scratch, as
// images/mockagent does (the build context goes through the Docker API, so this works from the dev container too).
func images(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() {
		for _, c := range []struct{ name, image string }{{"mockagent", agentImage}, {"mockgame", gameImage}} {
			dir, err := os.MkdirTemp("", "conformance-"+c.name)
			if err != nil {
				buildErr = err
				return
			}
			defer func() { _ = os.RemoveAll(dir) }()
			build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, c.name), "../testkit/cmd/"+c.name)
			build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
			if out, err := build.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("go build %s: %w: %s", c.name, err, out)
				return
			}
			df := fmt.Sprintf("FROM scratch\nCOPY %s /%s\nENTRYPOINT [\"/%s\"]\n", c.name, c.name, c.name)
			if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o600); err != nil {
				buildErr = err
				return
			}
			if out, err := exec.Command("docker", "build", "-q", "-t", c.image, dir).CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("docker build %s: %w: %s", c.image, err, out)
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
}

// fast are the contract's times scaled down so a run takes seconds; the mock game's misbehaviours below are sized
// against them.
func fast(level int, misbehave string) Options {
	return Options{
		Image: gameImage, AgentImage: agentImage, Ports: []int{7001, 7002},
		Env:         []string{fmt.Sprintf("MOCKGAME_LEVEL=%d", level), "MOCKGAME_PORTS=7001,7002", "MOCKGAME_MISBEHAVE=" + misbehave},
		PortsWithin: 20 * time.Second, HelloWithin: 5 * time.Second,
		Heartbeat: time.Second, HeartbeatSlack: 400 * time.Millisecond,
		ConfirmWithin: 3 * time.Second, ControlWithin: 2 * time.Second, MatchLength: 3 * time.Second, ExitWithin: 5 * time.Second,
	}
}

func run(t *testing.T, o Options) *Report {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	r, err := Run(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + r.String())
	return r
}

func TestMockGamePasses(t *testing.T) {
	images(t)
	for _, c := range []struct {
		name      string
		level     int
		misbehave string
		want      int
	}{
		{"level0", 0, "", 0},
		{"level1", 1, "", 1},
		{"level2", 2, "", 1},
		{"level3", 3, "", 1},
		{"level1-without-hello", 1, "NoHello", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := run(t, fast(c.level, c.misbehave))
			if !r.Passed() || r.Level != c.want {
				t.Errorf("level %d, passed %v; want level %d with every check passed", r.Level, r.Passed(), c.want)
			}
		})
	}
}

// misbehaviours maps each mockgame.Misbehaviour to the level it is shown at and the items it must fail. Items 6 and
// 7 are levels 2 and 3, outside this suite (MaxLevel).
var misbehaviours = map[string]struct {
	level     int
	misbehave string
	items     []int
}{
	"ListenLoopback":        {1, "ListenLoopback", []int{1, 9}},
	"ControlOnGamePort":     {2, "ControlOnGamePort", []int{1}},
	"OverclaimCapabilities": {1, "OverclaimCapabilities", []int{2}},
	"SkipHeartbeats":        {1, "SkipHeartbeats", []int{3}},
	"HeartbeatEvery":        {1, "HeartbeatEvery=2500ms", []int{3}},
	"NoConfirm":             {1, "NoConfirm", []int{3}},
	"ConfirmDelay":          {1, "ConfirmDelay=5s", []int{3}},
	"IgnoreJoinVerdict":     {1, "IgnoreJoinVerdict", []int{4}},
	"NoAuth":                {2, "NoAuth", []int{5}},
	"BadHealth":             {2, "BadHealth", []int{5}},
	"SlowControl":           {2, "SlowControl=3s", []int{5}},
	"NoReset":               {1, "NoReset", []int{8}},
	"NonZeroExit":           {0, "NonZeroExit", []int{9}},
}

// notInThisSuite are the misbehaviours of items 6 and 7, and NoHello, which is a level 0 game, not a failure.
var notInThisSuite = []string{"IgnoreDrain", "BadSnapshot", "NoHello"}

func TestMisbehaviourFailsItsCheck(t *testing.T) {
	for f := range reflect.TypeFor[mockgame.Misbehaviour]().Fields() {
		if _, ok := misbehaviours[f.Name]; !ok && !slices.Contains(notInThisSuite, f.Name) {
			t.Errorf("misbehaviour %s has no case here", f.Name)
		}
	}
	images(t)
	for name, c := range misbehaviours {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := run(t, fast(c.level, c.misbehave))
			var failed []int
			for _, ch := range r.Checks {
				if ch.Status == Fail && !slices.Contains(failed, ch.Item) {
					failed = append(failed, ch.Item)
				}
			}
			slices.Sort(failed)
			if !slices.Equal(failed, c.items) || r.Level != -1 {
				t.Errorf("failed items %v, level %d; want items %v and no level", failed, r.Level, c.items)
			}
		})
	}
}
