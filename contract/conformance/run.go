package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

// The agent's driver address inside its container, and the contract's ports (contract/testkit/cmd/mockagent).
const (
	driverAddr  = "127.0.0.1:7090"
	agentPort   = 7070 // the agent API (plan P1.2 D1)
	controlPort = 7071 // the control API's default (plan P1.2 D1)
)

// poll is how often the suite looks at the agent's observations and the game container.
const poll = 250 * time.Millisecond

// cleanupWithin bounds removing the containers, network and volume at the end of a run.
const cleanupWithin = 30 * time.Second

// The two players of every match the suite hands out: one with a seat the agent accepts, one with a bad seat.
const (
	goodPlayer = "p_admitted"
	badPlayer  = "p_badseat"
	badSeat    = "not-a-seat-token"
)

// Run checks the game image o.Image and returns the report. An error means the suite itself could not run (Docker,
// an image that cannot be pulled); a game that breaks the contract is a report with failed checks.
func Run(ctx context.Context, o Options) (*Report, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}
	s := &session{o: o, report: &Report{Image: o.Image, Level: -1},
		net: "fluxDockerNetwork_" + o.App, vol: "flux_" + o.App, agent: "fluxagent_" + o.App, game: "fluxgame_" + o.App}
	defer s.cleanup()
	if err := s.start(ctx); err != nil {
		return nil, err
	}
	if err := s.play(ctx); err != nil {
		return nil, err
	}
	if s.report.Passed() {
		s.report.Level = min(s.report.Accepted, MaxLevel)
	} else {
		s.report.GameLog, _ = s.docker(context.WithoutCancel(ctx), "logs", "--tail", "30", s.game)
	}
	return s.report, nil
}

type session struct {
	o      Options
	report *Report
	remote *mockagent.Remote

	net, vol, agent, game string
	created               []string // containers to remove
}

func (s *session) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.o.Log, "conformance: "+format+"\n", args...)
}

// docker runs the docker command and returns its trimmed standard output.
func (s *session) docker(ctx context.Context, args ...string) (string, error) {
	out, err := s.dockerBytes(ctx, args...)
	return strings.TrimSpace(string(out)), err
}

// dockerBytes runs the docker command and returns its standard output as is.
func (s *session) dockerBytes(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, s.o.Docker, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return nil, fmt.Errorf("docker %s: %w: %s", args[0], err, msg)
	}
	return out.Bytes(), nil
}

// start creates the app's network and volume, the mock agent, then the game, as FluxOS runs a slot's components
// (plan P1.2 F1, F4, F6): each named flux<component>_<app> with its component's hostname, no other alias.
func (s *session) start(ctx context.Context) error {
	label := "org.fluxarena.conformance=" + s.o.App
	if _, err := s.docker(ctx, "network", "create", "--label", label, s.net); err != nil {
		return err
	}
	if _, err := s.docker(ctx, "volume", "create", "--label", label, s.vol); err != nil {
		return err
	}
	uid, gid, err := s.gameUser(ctx)
	if err != nil {
		return err
	}
	s.logf("starting the mock agent %s (%s); the game runs as %d:%d", s.agent, s.o.AgentImage, uid, gid)
	s.created = append(s.created, s.agent)
	ports := make([]string, len(s.o.Ports))
	for i, p := range s.o.Ports {
		ports[i] = strconv.Itoa(p.Number)
	}
	// The agent's own image (driver mode) reads the game's host and ports as in a slot; the mock agent ignores them.
	args := []string{"run", "-d", "--name", s.agent, "--hostname", "agent", "--network", s.net, "--label", label,
		"-e", "GAME_HOST=" + s.game, "-e", "GAME_PORTS=" + strings.Join(ports, ","),
		"-v", s.vol + ":/game", s.o.AgentImage, "serve", "-slot", "slot-" + s.o.App, "-data", "/game",
		"-heartbeat-ms", strconv.FormatInt(s.o.Heartbeat.Milliseconds(), 10)}
	if uid != 0 || gid != 0 { // .arena/ is the game's (plan P1.2 D16)
		args = append(args, "-game-uid", strconv.Itoa(uid), "-game-gid", strconv.Itoa(gid))
	}
	if _, err := s.docker(ctx, args...); err != nil {
		return err
	}
	s.remote = mockagent.NewRemote(mockagent.DockerExec(s.o.Docker, s.agent, s.o.AgentBinary, driverAddr))
	deadline := time.Now().Add(s.o.PortsWithin)
	for {
		_, err := s.remote.Observed(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("conformance: the mock agent did not start: %w", err)
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
	s.logf("starting the game %s (%s)", s.game, s.o.Image)
	s.created = append(s.created, s.game)
	args = []string{"run", "-d", "--name", s.game, "--hostname", "game", "--network", s.net, "--label", label,
		"-v", s.vol + ":/data", "-e", "FLUX_APP_NAME=" + s.o.App, "-e", fmt.Sprintf("AGENT_URL=http://%s:%d", s.agent, agentPort)}
	for _, e := range s.o.Env {
		args = append(args, "-e", e)
	}
	_, err = s.docker(ctx, append(args, s.o.Image)...)
	return err
}

func (s *session) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupWithin)
	defer cancel()
	if s.remote != nil {
		s.remote.Close()
	}
	if len(s.created) > 0 {
		_, _ = s.docker(ctx, append([]string{"rm", "-f", "-v"}, s.created...)...)
	}
	_, _ = s.docker(ctx, "network", "rm", s.net)
	_, _ = s.docker(ctx, "volume", "rm", s.vol)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// gameState is the game container's state.
type gameState struct {
	Running  bool
	ExitCode int
	Started  time.Time
}

func (s *session) state(ctx context.Context) (gameState, error) {
	out, err := s.docker(ctx, "inspect", "-f", "{{.State.Running}} {{.State.ExitCode}} {{.State.StartedAt}}", s.game)
	if err != nil {
		return gameState{}, err
	}
	f := strings.Fields(out)
	if len(f) != 3 {
		return gameState{}, fmt.Errorf("docker inspect: %q", out)
	}
	code, err := strconv.Atoi(f[1])
	if err != nil {
		return gameState{}, err
	}
	started, err := time.Parse(time.RFC3339Nano, f[2])
	return gameState{Running: f[0] == "true", ExitCode: code, Started: started}, err
}

// waitFor polls the observations until cond holds (true), the deadline passes or the game exits (false).
func (s *session) waitFor(ctx context.Context, deadline time.Time, cond func(mockagent.Observations) bool) (mockagent.Observations, bool, error) {
	for {
		o, err := s.remote.Observed(ctx)
		if err != nil {
			return o, false, err
		}
		if cond(o) {
			return o, true, nil
		}
		st, err := s.state(ctx)
		if err != nil {
			return o, false, err
		}
		if !st.Running || time.Now().After(deadline) {
			o, err := s.remote.Observed(ctx) // what arrived meanwhile
			return o, err == nil && cond(o), err
		}
		if err := sleep(ctx, poll); err != nil {
			return o, false, err
		}
	}
}

// waitExit waits until the game exits or the deadline passes.
func (s *session) waitExit(ctx context.Context, deadline time.Time) (gameState, error) {
	for {
		st, err := s.state(ctx)
		if err != nil || !st.Running || time.Now().After(deadline) {
			return st, err
		}
		if err := sleep(ctx, poll); err != nil {
			return st, err
		}
	}
}

// play runs the checks in order: ports, then hello decides the level 0 or level 1 path.
func (s *session) play(ctx context.Context) error {
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if err := s.checkPorts(ctx, st.Started); err != nil {
		return err
	}
	o, said, err := s.waitFor(ctx, st.Started.Add(s.o.HelloWithin), func(o mockagent.Observations) bool { return len(o.Hellos) > 0 })
	if err != nil {
		return err
	}
	if said {
		s.report.Declared, s.report.Accepted = o.Hellos[0].Body.Level, o.Level
		s.logf("hello: level %d declared, %d accepted", s.report.Declared, s.report.Accepted)
		if !s.checkHello(o) {
			return s.level0(ctx)
		}
	} else {
		s.logf("no hello within %s: the game runs at level 0", s.o.HelloWithin)
	}
	if !said || s.report.Accepted == 0 {
		return s.level0(ctx)
	}
	return s.level1(ctx, o.Hellos[0].Body)
}

// checkPorts is items 1 and 9's ports: every declared port listens on 0.0.0.0 (or ::) with its declared protocol
// within PortsWithin of the start, as the game's own network namespace shows (a sidecar container sharing it lists the
// sockets, so it works for any image and for UDP), and its TCP side answers from the agent's container (a UDP port
// cannot be probed without the game's protocol, so its wildcard socket counts; the test client uses it).
func (s *session) checkPorts(ctx context.Context, started time.Time) error {
	deadline := started.Add(s.o.PortsWithin)
	var socks []mockagent.Socket
	var openAt time.Time
	for {
		got, err := s.listening(ctx)
		if err == nil {
			socks = got
			if missing, _ := wildcard(s.o.Ports, socks); len(missing) == 0 {
				openAt = time.Now()
				break
			}
		}
		st, serr := s.state(ctx)
		if serr != nil {
			return serr
		}
		if !st.Running || time.Now().After(deadline) {
			break
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
	missing, detail := wildcard(s.o.Ports, socks)
	if len(missing) == 0 {
		s.report.add(1, "ports", "the game's ports listen on 0.0.0.0 within "+s.o.PortsWithin.String(), Pass,
			"%s, %s after the start", detail, round(openAt.Sub(started)))
	} else {
		s.report.add(1, "ports", "the game's ports listen on 0.0.0.0 within "+s.o.PortsWithin.String(), Fail, "%s", detail)
	}
	var problems []string
	for _, p := range s.o.Ports {
		tcp, udp := false, false
		for _, k := range socks {
			if k.Port == p.Number {
				tcp, udp = tcp || k.Proto == TCP, udp || (k.Proto == UDP && k.Wildcard())
			}
		}
		if p.Protocol != UDP && tcp {
			if err := s.remote.Probe(ctx, s.game, []int{p.Number}, s.o.ControlWithin); err != nil {
				problems = append(problems, fmt.Sprintf("%s:%d does not answer from the agent's container: %v", s.game, p.Number, err))
			}
		}
		if (p.Protocol != UDP && !tcp) || (p.Protocol != TCP && !udp) {
			problems = append(problems, fmt.Sprintf("nothing reachable listens on %s", p))
		}
	}
	if len(problems) == 0 {
		s.report.add(9, "ports", "the game listens on its build's ports, reachable from the agent", Pass,
			"%s answers on %v", s.game, s.o.Ports)
	} else {
		s.report.add(9, "ports", "the game listens on its build's ports, reachable from the agent", Fail, "%s", strings.Join(problems, "; "))
	}
	return nil
}

// listening lists the sockets in the game's network namespace, from a sidecar of the agent image.
func (s *session) listening(ctx context.Context) ([]mockagent.Socket, error) {
	out, err := s.docker(ctx, "run", "--rm", "--network", "container:"+s.game, "--entrypoint", s.o.AgentBinary,
		s.o.AgentImage, "listening")
	if err != nil {
		return nil, err
	}
	var socks []mockagent.Socket
	return socks, json.Unmarshal([]byte(out), &socks)
}

// wildcard returns the ports without a socket on 0.0.0.0 or :: for each of their protocols, and a description of
// every port.
func wildcard(ports []Port, socks []mockagent.Socket) (missing []Port, detail string) {
	var parts []string
	for _, p := range ports {
		var wild, other []string
		for _, k := range socks {
			if k.Port != p.Number {
				continue
			}
			if k.Wildcard() {
				wild = appendNew(wild, k.Proto)
			} else {
				other = appendNew(other, k.Proto+" on "+k.IP)
			}
		}
		var lacking []string
		for _, proto := range []string{TCP, UDP} {
			if (p.Protocol == proto || p.Protocol == Both) && !slices.Contains(wild, proto) {
				lacking = append(lacking, proto)
			}
		}
		switch {
		case len(lacking) == 0:
			parts = append(parts, fmt.Sprintf("%s (%s)", p, strings.Join(wild, ", ")))
		case len(other) > 0:
			missing = append(missing, p)
			parts = append(parts, fmt.Sprintf("%s: no %s on 0.0.0.0, only %s", p, strings.Join(lacking, " or "), strings.Join(other, ", ")))
		default:
			missing = append(missing, p)
			parts = append(parts, fmt.Sprintf("%s: no %s listens", p, strings.Join(lacking, " or ")))
		}
	}
	return missing, strings.Join(parts, "; ")
}

func appendNew(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

// checkHello is item 2's hello: valid against the schema, with a contract major the agent supports. It returns
// false when the agent refused the hello (409), so the game must carry on at level 0; an invalid hello the agent
// still accepted fails the check and the game is checked at the level accepted.
func (s *session) checkHello(o mockagent.Observations) bool {
	const what = "hello is valid against the contract's schema"
	h := o.Hellos[0].Body
	if major, _, _ := strings.Cut(h.Contract, "."); major != strconv.Itoa(testkit.Major) {
		s.report.add(2, "hello", what, Fail, "contract %s; the agent supports %s and answered 409, so the game should run at level 0", h.Contract, testkit.Contract)
		return false
	}
	switch {
	case len(o.HelloRaw) == 0:
		s.report.add(2, "hello", what, Fail, "the hello body was not recorded")
	default:
		if err := validate("agent", "Hello", o.HelloRaw[0]); err != nil {
			s.report.add(2, "hello", what, Fail, "%v", err)
		} else {
			s.report.add(2, "hello", what, Pass, "contract %s, level %d, capabilities %v", h.Contract, h.Level, caps(h))
		}
	}
	return true
}

func caps(h agentapi.Hello) []string {
	if h.Capabilities == nil {
		return nil
	}
	return *h.Capabilities
}

// match hands out match n: two players, one whose seat the agent accepts and one whose seat it refuses.
func (s *session) match(ctx context.Context, n int) (agentapi.MatchContext, error) {
	id := fmt.Sprintf("m_%s_%d", s.o.App, n)
	seat, err := s.remote.Seat(ctx, id, goodPlayer)
	if err != nil {
		return agentapi.MatchContext{}, err
	}
	m, err := s.remote.Allocate(ctx, agentapi.MatchContext{
		MatchId: id, MatchToken: "conformance", Port: s.o.Ports[0].Number, ContainerPort: s.o.Ports[0].Number,
		MaxDurationS: int(s.o.MatchLength / time.Second),
		Players:      []agentapi.Player{{PlayerId: goodPlayer, Seat: seat}, {PlayerId: badPlayer, Seat: badSeat}},
	})
	if err == nil {
		s.logf("match %s handed out", id)
	}
	return m, err
}

// level0 is item 9's exit: the game plays the match from match.json and exits with code 0. A game that has not
// ended the match by its maxDurationS (plus ExitWithin) gets `restart` with "now", which it must also exit 0 on.
func (s *session) level0(ctx context.Context) error {
	const what = "a level 0 game exits with code 0 after a match"
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if !st.Running {
		s.report.add(9, "exit", what, Fail, "the game exited with code %d before a match", st.ExitCode)
		return nil
	}
	m, err := s.match(ctx, 1)
	if err != nil {
		return err
	}
	st, err = s.waitExit(ctx, m.AllocatedAt.Add(s.o.MatchLength+s.o.ExitWithin))
	if err != nil {
		return err
	}
	how := "after its match"
	if st.Running {
		s.logf("the game is still running after maxDurationS; writing restart now")
		if err := s.remote.RequestRestart(ctx, true); err != nil {
			return err
		}
		how = "on restart \"now\", since it had not ended its match by maxDurationS"
		if st, err = s.waitExit(ctx, time.Now().Add(s.o.ExitWithin)); err != nil {
			return err
		}
	}
	switch {
	case st.Running:
		s.report.add(9, "exit", what, Fail, "the game did not exit within %s of restart \"now\"", s.o.ExitWithin)
	case st.ExitCode != 0:
		s.report.add(9, "exit", what, Fail, "the game exited with code %d %s", st.ExitCode, how)
	default:
		s.report.add(9, "exit", what, Pass, "exited with code 0 %s", how)
	}
	return nil
}

// level1 is items 1 (control port), 2, 3, 4, 5 and 8 for a game that said hello.
func (s *session) level1(ctx context.Context, h agentapi.Hello) error {
	s.report.add(9, "agent", "the game reaches the agent at AGENT_URL", Pass, "hello reached http://%s:%d", s.agent, agentPort)
	endpoints, err := ControlEndpoints(h.Level, caps(h))
	if err != nil {
		return err
	}
	port := controlPort
	if h.ControlPort != nil {
		port = *h.ControlPort
	}
	if len(endpoints) > 0 {
		const what = "the control port is not one of the game's published ports"
		if slices.Contains(numbers(s.o.Ports), port) {
			s.report.add(1, "control port", what, Fail, "controlPort %d is one of the build's ports %v", port, s.o.Ports)
		} else {
			s.report.add(1, "control port", what, Pass, "controlPort %d", port)
		}
	}

	m1, err := s.match(ctx, 1)
	if err != nil {
		return err
	}
	clients, err := s.startClients(ctx, m1)
	if err != nil {
		return err
	}
	confirmed := func(id string) func(mockagent.Observations) bool {
		return func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
				return r.Body.MatchId != nil && *r.Body.MatchId == id
			})
		}
	}
	const confirmWhat = "an allocation is confirmed within "
	if o, ok, err := s.waitFor(ctx, m1.AllocatedAt.Add(s.o.ConfirmWithin), confirmed(m1.MatchId)); err != nil {
		return err
	} else if ok {
		at := o.Readies[slices.IndexFunc(o.Readies, func(r mockagent.Timed[agentapi.Ready]) bool {
			return r.Body.MatchId != nil && *r.Body.MatchId == m1.MatchId
		})].At
		s.report.add(3, "confirm", confirmWhat+s.o.ConfirmWithin.String(), Pass, "confirmed after %s", round(at.Sub(m1.AllocatedAt)))
	} else {
		s.report.add(3, "confirm", confirmWhat+s.o.ConfirmWithin.String(), Fail, "%s not confirmed within %s", m1.MatchId, s.o.ConfirmWithin)
	}

	ended := func(id string) func(mockagent.Observations) bool {
		return func(o mockagent.Observations) bool {
			return slices.ContainsFunc(o.Ended, func(e mockagent.Timed[agentapi.MatchEnded]) bool { return e.Body.MatchId == id })
		}
	}
	o, over, err := s.waitFor(ctx, m1.AllocatedAt.Add(s.o.MatchLength+s.o.ExitWithin), ended(m1.MatchId))
	if err != nil {
		return err
	}
	status, detail := checkSeat(o, m1.MatchId, badPlayer)
	if status == NotRun {
		detail += "; " + s.clientsSaid(ctx, clients)
	}
	s.report.add(4, "seat", "a player whose seat the agent refuses is not admitted", status, "%s", detail)

	if err := s.checkReset(ctx, over, len(o.Hellos)); err != nil {
		return err
	}
	// Give the heartbeats time to reach MinHeartbeats: that many intervals, each at its latest, after hello.
	enough := o.Hellos[0].At.Add(time.Duration(s.o.MinHeartbeats+1) * (s.o.Heartbeat + s.o.HeartbeatSlack))
	o, _, err = s.waitFor(ctx, enough, func(o mockagent.Observations) bool { return len(o.Heartbeats) > s.o.MinHeartbeats })
	if err != nil {
		return err
	}
	status, detail = checkHeartbeats(o.Heartbeats, s.o.Heartbeat, s.o.HeartbeatSlack, s.o.MinHeartbeats)
	s.report.add(3, "heartbeats", fmt.Sprintf("heartbeats every %s ± %s", s.o.Heartbeat, s.o.HeartbeatSlack), status, "%s", detail)

	if len(endpoints) > 0 { // last: a game that ignores the secret may act on these calls
		return s.checkControl(ctx, h, port, endpoints)
	}
	return nil
}

// checkReset is item 8: after match/ended answered `reset` (the mock agent's answer), the game takes the next match
// without exiting or saying hello again.
func (s *session) checkReset(ctx context.Context, ended bool, hellos int) error {
	const what = "after match/ended says reset, the game takes the next match without a restart"
	if !ended {
		st, err := s.state(ctx)
		if err != nil {
			return err
		}
		if !st.Running {
			s.report.add(8, "reset", what, Fail, "the game exited with code %d during its match", st.ExitCode)
		} else {
			s.report.add(8, "reset", what, Fail, "the game did not end its match by maxDurationS (%s after the allocation, plus %s) with match/ended", s.o.MatchLength, s.o.ExitWithin)
		}
		return nil
	}
	m2, err := s.match(ctx, 2)
	if err != nil {
		return err
	}
	o, taken, err := s.waitFor(ctx, m2.AllocatedAt.Add(s.o.ConfirmWithin), func(o mockagent.Observations) bool {
		return slices.ContainsFunc(o.Taken, func(t mockagent.Timed[string]) bool { return t.Body == m2.MatchId })
	})
	if err != nil {
		return err
	}
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	switch {
	case !st.Running:
		s.report.add(8, "reset", what, Fail, "the game exited with code %d after match/ended said reset", st.ExitCode)
	case len(o.Hellos) > hellos:
		s.report.add(8, "reset", what, Fail, "the game said hello again after match/ended said reset")
	case !taken:
		s.report.add(8, "reset", what, Fail, "the game did not take the next match within %s", s.o.ConfirmWithin)
	default:
		s.report.add(8, "reset", what, Pass, "took %s with the same process", m2.MatchId)
	}
	return nil
}

// checkControl is items 2 and 5 for a game that declares a control API: with level 2 declared, `health` answers
// with the secret within ControlWithin and matches its schema; then every endpoint of a declared capability is called
// without the secret, at once, and must answer 401 (item 5), not be missing (item 2). Calls with the secret to the
// other endpoints, which change the game's state, come with level 2's checks (D12).
func (s *session) checkControl(ctx context.Context, h agentapi.Hello, port int, endpoints []Endpoint) error {
	base := fmt.Sprintf("http://%s:%d/v1", s.game, port)
	timeout := int(s.o.ControlWithin.Milliseconds())
	if h.Level >= 2 {
		const what = "health answers with the slot secret within "
		r, err := s.remote.Call(ctx, mockagent.CallRequest{Method: "GET", URL: base + "/health", Secret: true, TimeoutMs: timeout})
		if err != nil {
			return err
		}
		switch {
		case r.TimedOut:
			s.report.add(5, "answers", what+s.o.ControlWithin.String(), Fail, "no answer within %s", s.o.ControlWithin)
		case r.Error != "":
			s.report.add(5, "answers", what+s.o.ControlWithin.String(), Fail, "%s", r.Error)
		case r.Status != 200:
			s.report.add(5, "answers", what+s.o.ControlWithin.String(), Fail, "status %d", r.Status)
		default:
			if err := validate("control", "Health", []byte(r.Body)); err != nil {
				s.report.add(5, "answers", what+s.o.ControlWithin.String(), Fail, "the answer does not match the schema: %v", err)
			} else {
				s.report.add(5, "answers", what+s.o.ControlWithin.String(), Pass, "answered in %d ms: %s", r.Ms, strings.TrimSpace(r.Body))
			}
		}
	}
	replies := make([]mockagent.CallReply, len(endpoints))
	errs := make([]error, len(endpoints))
	call := func(i int) {
		e := endpoints[i]
		req := mockagent.CallRequest{Method: e.Method, URL: base + e.Path, TimeoutMs: timeout}
		if e.Method == "POST" || e.Method == "PUT" {
			req.Body = "{}"
		}
		replies[i], errs[i] = s.remote.Call(ctx, req)
	}
	// All at once, except restart: a game that answers it without the secret exits, and the calls after it would
	// find nothing listening. It goes alone, last.
	var wg sync.WaitGroup
	last := -1
	for i, e := range endpoints {
		if e.Capability == "restart" {
			last = i
			continue
		}
		wg.Go(func() { call(i) })
	}
	wg.Wait()
	if last >= 0 {
		call(last)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	var missing, open []string
	for i, e := range endpoints {
		switch item, problem := unauthenticated(e, replies[i], s.o.ControlWithin); item {
		case 2:
			missing = append(missing, problem)
		case 5:
			open = append(open, problem)
		}
	}
	if !st.Running && len(open) > 0 {
		missing = nil // the game exited on a call it should have refused: a missing answer proves nothing more
	}
	const servedWhat = "every declared capability is served"
	if len(missing) == 0 {
		s.report.add(2, "capabilities", servedWhat, Pass, "%d control endpoint(s) served", len(endpoints))
	} else {
		s.report.add(2, "capabilities", servedWhat, Fail, "%s", strings.Join(missing, "; "))
	}
	const secretWhat = "control calls without the slot secret get 401"
	switch {
	case len(missing) == len(endpoints) && len(open) == 0: // nothing answered: item 2 says so
	case len(open) == 0:
		s.report.add(5, "secret", secretWhat, Pass, "%d endpoint(s) refused the call", len(endpoints)-len(missing))
	default:
		s.report.add(5, "secret", secretWhat, Fail, "%s", strings.Join(open, "; "))
	}
	return nil
}
