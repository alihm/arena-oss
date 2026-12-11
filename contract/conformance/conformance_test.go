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
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// The suite's own tests (plan P1.2 T02's done-when, D14–D16): the mock game passes at levels 0 and 1, over every
// protocol with a test client and as a non-root user, and each scripted misbehaviour fails the check of the
// conformance item it breaks, and no other. They run the real suite against images built from contract/testkit/cmd,
// on the host's Docker, with the contract's times scaled down.

const (
	agentImage     = "arena-oss-test/mockagent:dev"
	realAgentImage = "arena-oss-test/agent:dev" // the agent itself, in its driver mode (plan P1.2 T04)
	gameImage      = "arena-oss-test/mockgame:dev"
	gameUIDImage   = "arena-oss-test/mockgame:uid"   // runs as 65532:65532
	gameNamedImage = "arena-oss-test/mockgame:named" // runs as the user "game" of its /etc/passwd (1234:1234)
	clientImage    = "arena-oss-test/mockclient:dev"
)

var (
	buildOnce sync.Once
	buildErr  error
)

// images builds the mock binaries for Linux and puts them in images FROM scratch, as images/mockagent does (the build
// context goes through the Docker API, so this works from the dev container too).
func images(t *testing.T) {
	t.Helper()
	buildOnce.Do(func() { buildErr = buildImages() })
	if buildErr != nil {
		t.Fatal(buildErr)
	}
}

func buildImages() error {
	dir, err := os.MkdirTemp("", "conformance-images")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for bin, pkg := range map[string]string{"mockagent": "../testkit/cmd/mockagent", "mockgame": "../testkit/cmd/mockgame",
		"mockclient": "../testkit/cmd/mockclient", "agent": "../../agent/cmd/agent"} {
		build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, bin), pkg)
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
		if out, err := build.CombinedOutput(); err != nil {
			return fmt.Errorf("go build %s: %w: %s", bin, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "passwd"), []byte("root:x:0:0::/:/mockgame\ngame:x:1234:1234::/:/mockgame\n"), 0o600); err != nil {
		return err
	}
	for image, df := range map[string]string{
		agentImage:     "COPY mockagent /mockagent\nENTRYPOINT [\"/mockagent\"]",
		realAgentImage: "COPY agent /agent\nENTRYPOINT [\"/agent\"]",
		gameImage:      "COPY mockgame /mockgame\nENTRYPOINT [\"/mockgame\"]",
		gameUIDImage:   "COPY mockgame /mockgame\nUSER 65532:65532\nENTRYPOINT [\"/mockgame\"]",
		gameNamedImage: "COPY mockgame /mockgame\nCOPY passwd /etc/passwd\nUSER game\nENTRYPOINT [\"/mockgame\"]",
		clientImage:    "COPY mockclient /mockclient\nENTRYPOINT [\"/mockclient\"]",
	} {
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"+df+"\n"), 0o600); err != nil {
			return err
		}
		if out, err := exec.Command("docker", "build", "-q", "-t", image, dir).CombinedOutput(); err != nil {
			return fmt.Errorf("docker build %s: %w: %s", image, err, out)
		}
	}
	return nil
}

// fast are the contract's times scaled down so a run takes seconds; the mock game's misbehaviours below are sized
// against them. The game serves two echo ports (TCP and UDP) and simulates its players' joins.
func fast(level int, misbehave string) Options {
	return Options{
		Image: gameImage, AgentImage: agentImage, Ports: []Port{{7001, Both}, {7002, Both}},
		Env:         []string{fmt.Sprintf("MOCKGAME_LEVEL=%d", level), "MOCKGAME_PORTS=7001,7002", "MOCKGAME_MISBEHAVE=" + misbehave},
		PortsWithin: 20 * time.Second, HelloWithin: 5 * time.Second,
		Heartbeat: time.Second, HeartbeatSlack: 400 * time.Millisecond,
		ConfirmWithin: 3 * time.Second, ControlWithin: 2 * time.Second, MatchLength: 3 * time.Second, ExitWithin: 5 * time.Second,
	}
}

// overClients is a game whose players join only by connecting over transport, with the mock client as test client.
func overClients(o Options, transport string) Options {
	o.Ports = []Port{{7001, mockwire.Protocol(transport)}}
	o.Env = append(o.Env, "MOCKGAME_PORTS=7001/"+transport, "MOCKGAME_JOINS=clients")
	o.ClientImage, o.ClientEnv = clientImage, []string{"MOCKCLIENT_TRANSPORT=" + transport, "MOCKCLIENT_WITHIN=30s"}
	// Item 4 needs a heartbeat after the bad seat's refusal, inside the match: a client container's start and its
	// handshake can take most of 3 s on a loaded machine.
	o.MatchLength = 10 * time.Second
	return o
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

func wantPass(t *testing.T, r *Report, level int) {
	t.Helper()
	if !r.Passed() || r.Level != level {
		t.Errorf("level %d, passed %v; want level %d with every check passed", r.Level, r.Passed(), level)
	}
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
			wantPass(t, run(t, fast(c.level, c.misbehave)), c.want)
		})
	}
}

// TestTestClientOverEveryProtocol: a game that admits only players who connect passes level 1 over each protocol a
// game may use (D14): the test client joins with a good seat and a bad one, and item 4 runs.
func TestTestClientOverEveryProtocol(t *testing.T) {
	images(t)
	for _, transport := range mockwire.Transports {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			r := run(t, overClients(fast(1, ""), transport))
			wantPass(t, r, 1)
		})
	}
}

// TestNonRootGame: a game image that runs as another user than root reads its secret and slot certificate and writes
// its level 0 files, because the agent gives .arena/ to the image's user (D16), numeric or named.
func TestNonRootGame(t *testing.T) {
	images(t)
	for name, c := range map[string]struct {
		image string
		o     Options
		want  int
	}{
		"uid-level2-quic": {gameUIDImage, overClients(fast(2, ""), mockwire.QUIC), 1}, // the secret and the TLS key, both 0600
		"named-level0":    {gameNamedImage, fast(0, ""), 0},                           // writes .arena/ended
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c.o.Image = c.image
			wantPass(t, run(t, c.o), c.want)
		})
	}
}

// TestWithoutTestClient: without a test client, a game that admits only connecting players cannot show item 4, which
// is not run (D13): no failure, and no level.
func TestWithoutTestClient(t *testing.T) {
	images(t)
	o := overClients(fast(1, ""), mockwire.TCP)
	o.ClientImage, o.ClientEnv = "", nil
	r := run(t, o)
	for _, c := range r.Checks {
		if c.Status != Pass && (c.Item != 4 || c.Status != NotRun) {
			t.Errorf("item %d %s: %s", c.Item, c.Name, c.Status)
		}
	}
	if r.Passed() || r.Level != -1 {
		t.Errorf("passed %v at level %d; want item 4 not run and no level", r.Passed(), r.Level)
	}
}

// misbehaviours maps each mockgame.Misbehaviour to how it is shown and the items it must fail. Items 6 and 7 are
// levels 2 and 3, outside this suite (MaxLevel).
var misbehaviours = map[string]struct {
	level     int
	misbehave string
	client    string // a transport: players join through the test client
	items     []int
}{
	"ListenLoopback":           {1, "ListenLoopback", "", []int{1, 9}},
	"ControlOnGamePort":        {2, "ControlOnGamePort", "", []int{1}},
	"OverclaimCapabilities":    {1, "OverclaimCapabilities", "", []int{2}},
	"SkipHeartbeats":           {1, "SkipHeartbeats", "", []int{3}},
	"HeartbeatEvery":           {1, "HeartbeatEvery=2500ms", "", []int{3}},
	"NoConfirm":                {1, "NoConfirm", "", []int{3}},
	"ConfirmDelay":             {1, "ConfirmDelay=5s", "", []int{3}},
	"IgnoreJoinVerdict":        {1, "IgnoreJoinVerdict", "", []int{4}},
	"IgnoreJoinVerdict/client": {1, "IgnoreJoinVerdict", mockwire.WebTransport, []int{4}},
	"NoAuth":                   {2, "NoAuth", "", []int{5}},
	"BadHealth":                {2, "BadHealth", "", []int{5}},
	"SlowControl":              {2, "SlowControl=3s", "", []int{5}},
	"NoReset":                  {1, "NoReset", "", []int{8}},
	"IgnoreMaxDuration":        {1, "IgnoreMaxDuration", "", []int{8}},
	"NonZeroExit":              {0, "NonZeroExit", "", []int{9}},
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
			o := fast(c.level, c.misbehave)
			if c.client != "" {
				o = overClients(o, c.client)
			}
			r := run(t, o)
			if failed := failedItems(r); !slices.Equal(failed, c.items) || r.Level != -1 {
				t.Errorf("failed items %v, level %d; want items %v and no level", failedItems(r), r.Level, c.items)
			}
		})
	}
}

// failedItems are the items with a failed check, in order.
func failedItems(r *Report) []int {
	var failed []int
	for _, ch := range r.Checks {
		if ch.Status == Fail && !slices.Contains(failed, ch.Item) {
			failed = append(failed, ch.Item)
		}
	}
	slices.Sort(failed)
	return failed
}

// TestRealAgent (plan P1.2 T04): the suite passes the mock game at levels 0 to 3 with the agent itself in place of
// the mock agent, so the agent and the contract's checks agree; and a game that breaks a rule the agent enforces
// still fails that item.
func TestRealAgent(t *testing.T) {
	images(t)
	for _, c := range []struct {
		name      string
		level     int
		misbehave string
		want      int
		fails     []int
	}{
		{"level0", 0, "", 0, nil},
		{"level1", 1, "", 1, nil},
		{"level3", 3, "", 1, nil},
		{"level1-without-hello", 1, "NoHello", 0, nil},
		{"ignore-join-verdict", 1, "IgnoreJoinVerdict", 1, []int{4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := fast(c.level, c.misbehave)
			o.AgentImage, o.AgentBinary = realAgentImage, "/agent"
			r := run(t, o)
			if c.fails == nil {
				wantPass(t, r, c.want)
				return
			}
			if got := failedItems(r); !slices.Equal(got, c.fails) {
				t.Errorf("failed items %v, want %v", got, c.fails)
			}
		})
	}
}
