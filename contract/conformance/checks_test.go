package conformance

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit"
	"github.com/runonflux/arena-oss/contract/testkit/mockagent"
)

func beats(start time.Time, gaps ...time.Duration) []mockagent.Timed[agentapi.Heartbeat] {
	out := []mockagent.Timed[agentapi.Heartbeat]{{At: start}}
	for _, g := range gaps {
		start = start.Add(g)
		out = append(out, mockagent.Timed[agentapi.Heartbeat]{At: start})
	}
	return out
}

func TestCheckHeartbeats(t *testing.T) {
	t0 := time.Now()
	s := time.Second
	for name, c := range map[string]struct {
		beats []mockagent.Timed[agentapi.Heartbeat]
		want  Status
	}{
		"on time":    {beats(t0, 5*s, 4500*time.Millisecond, 6*s), Pass},
		"too few":    {beats(t0, 5*s), Fail},
		"none":       {nil, Fail},
		"one late":   {beats(t0, 5*s, 6100*time.Millisecond, 5*s), Fail},
		"one early":  {beats(t0, 5*s, 3900*time.Millisecond, 5*s), Fail},
		"edge slack": {beats(t0, 4*s, 6*s), Pass},
	} {
		if got, detail := checkHeartbeats(c.beats, 5*s, s, 3); got != c.want {
			t.Errorf("%s: %s (%s), want %s", name, got, detail, c.want)
		}
	}
}

func TestCheckSeat(t *testing.T) {
	t0 := time.Now()
	id := "m1"
	join := func(at time.Duration, player string, ok bool) mockagent.Timed[mockagent.Join] {
		return mockagent.Timed[mockagent.Join]{At: t0.Add(at), Body: mockagent.Join{
			Request: agentapi.PlayerJoined{MatchId: id, PlayerId: player}, Verdict: agentapi.JoinVerdict{Ok: ok}}}
	}
	beat := func(at time.Duration, players int) mockagent.Timed[agentapi.Heartbeat] {
		return mockagent.Timed[agentapi.Heartbeat]{At: t0.Add(at), Body: testkit.Beat(agentapi.MatchLoad{MatchId: id, Players: players})}
	}
	joins := []mockagent.Timed[mockagent.Join]{join(1, "good", true), join(2, "bad", false)}
	for name, c := range map[string]struct {
		o    mockagent.Observations
		want Status
	}{
		"rejected":        {mockagent.Observations{Joins: joins, Heartbeats: []mockagent.Timed[agentapi.Heartbeat]{beat(0, 2), beat(3, 1)}}, Pass},
		"kept":            {mockagent.Observations{Joins: joins, Heartbeats: []mockagent.Timed[agentapi.Heartbeat]{beat(3, 1), beat(4, 2)}}, Fail},
		"last before bad": {mockagent.Observations{Joins: joins, Heartbeats: []mockagent.Timed[agentapi.Heartbeat]{beat(0, 2)}}, NotRun},
		"no join":         {mockagent.Observations{Joins: joins[:1], Heartbeats: []mockagent.Timed[agentapi.Heartbeat]{beat(3, 1)}}, NotRun},
		"after the end": {mockagent.Observations{Joins: joins, Heartbeats: []mockagent.Timed[agentapi.Heartbeat]{beat(3, 1), beat(6, 2)},
			Ended: []mockagent.Timed[agentapi.MatchEnded]{{At: t0.Add(5), Body: agentapi.MatchEnded{MatchId: id}}}}, Pass},
	} {
		if got, detail := checkSeat(c.o, id, "bad"); got != c.want {
			t.Errorf("%s: %s (%s), want %s", name, got, detail, c.want)
		}
	}
}

func TestUnauthenticated(t *testing.T) {
	room := Endpoint{Capability: "rooms", Method: "POST", Path: "/rooms/x/end", Answers404: true}
	drain := Endpoint{Capability: "drain", Method: "POST", Path: "/drain"}
	for _, c := range []struct {
		e    Endpoint
		r    mockagent.CallReply
		item int
	}{
		{drain, mockagent.CallReply{Status: http.StatusUnauthorized}, 0},
		{drain, mockagent.CallReply{Status: http.StatusAccepted}, 5},
		{drain, mockagent.CallReply{Status: http.StatusBadRequest}, 5},
		{drain, mockagent.CallReply{Status: http.StatusNotFound}, 2},
		{room, mockagent.CallReply{Status: http.StatusNotFound}, 5},
		{drain, mockagent.CallReply{Status: http.StatusMethodNotAllowed}, 2},
		{drain, mockagent.CallReply{Error: "connection refused"}, 2},
		{drain, mockagent.CallReply{Error: "context deadline exceeded", TimedOut: true}, 5},
	} {
		if item, _ := unauthenticated(c.e, c.r, time.Second); item != c.item {
			t.Errorf("%s %+v: item %d, want %d", c.e.Path, c.r, item, c.item)
		}
	}
}

// TestControlEndpoints: the endpoint table comes from control.yaml's x-capability, so a level 3 game declaring every
// capability is called on every operation, and a level 1 game declaring none on none.
func TestControlEndpoints(t *testing.T) {
	all, err := ControlEndpoints(3, append(testkit.Capabilities(3), "multiroom"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile("../openapi/control.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if operations := strings.Count(string(spec), "x-capability:"); len(all) != operations {
		t.Errorf("%d endpoints, want every one of control.yaml's %d operations", len(all), operations)
	}
	for _, e := range all {
		if strings.ContainsAny(e.Path, "{}") || (strings.Contains(e.Path, pathValue) != e.Answers404 && e.Capability != "restore") {
			t.Errorf("%+v: parameters filled, and a 404 answer exactly where a room or command is named", e)
		}
	}
	none, err := ControlEndpoints(1, nil)
	if err != nil || len(none) != 0 {
		t.Errorf("level 1 without capabilities: %v, %v", none, err)
	}
	two, err := ControlEndpoints(2, []string{"drain"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range two {
		got = append(got, e.Method+" "+e.Path)
	}
	if want := []string{"DELETE /drain", "POST /drain", "GET /health"}; !slices.Equal(got, want) {
		t.Errorf("level 2 with drain: %v, want %v", got, want)
	}
}

func TestValidate(t *testing.T) {
	if err := validate("agent", "Hello", []byte(`{"contract":"1.0","level":1,"future":true}`)); err != nil {
		t.Errorf("a valid hello with an unknown field: %v", err)
	}
	for _, bad := range []string{`{"level":1}`, `{"contract":"1","level":1}`, `{"contract":"1.0","level":7}`, `not json`} {
		if err := validate("agent", "Hello", []byte(bad)); err == nil {
			t.Errorf("hello %s passed", bad)
		}
	}
	if err := validate("control", "Health", []byte(`{"status":"sick"}`)); err == nil {
		t.Error("health with an unknown status passed")
	}
}

func TestWildcard(t *testing.T) {
	socks := []mockagent.Socket{{Proto: "tcp", IP: "::", Port: 7001}, {Proto: "udp", IP: "0.0.0.0", Port: 7001},
		{Proto: "tcp", IP: "127.0.0.1", Port: 7002}, {Proto: "udp", IP: "0.0.0.0", Port: 7004}}
	ports := []Port{{7001, Both}, {7002, TCP}, {7003, UDP}, {7004, UDP}, {7004, Both}}
	missing, detail := wildcard(ports, socks)
	if want := []Port{{7002, TCP}, {7003, UDP}, {7004, Both}}; !slices.Equal(missing, want) {
		t.Errorf("missing %v, want %v (%s)", missing, want, detail)
	}
}

func TestParsePort(t *testing.T) {
	for in, want := range map[string]Port{"7001": {7001, UDP}, " 7002/tcp": {7002, TCP}, "7003/both": {7003, Both}} {
		if got, err := ParsePort(in); err != nil || got != want {
			t.Errorf("%q: %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "x", "0", "70000", "7001/sctp"} {
		if _, err := ParsePort(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestResolveUser(t *testing.T) {
	passwd := []byte("root:x:0:0:root:/root:/bin/sh\ngame:x:1234:1300::/home/game:/bin/sh\n")
	groups := []byte("root:x:0:\nplayers:x:1500:\n")
	for _, c := range []struct {
		user, group string
		uid, gid    int
	}{
		{"game", "", 1234, 1300},
		{"1234", "", 1234, 1300},
		{"65532", "", 65532, 0},
		{"65532", "65533", 65532, 65533},
		{"game", "players", 1234, 1500},
		{"game", "42", 1234, 42},
	} {
		uid, gid, err := resolveUser(c.user, c.group, passwd, groups)
		if err != nil || uid != c.uid || gid != c.gid {
			t.Errorf("%s:%s = %d:%d, %v; want %d:%d", c.user, c.group, uid, gid, err, c.uid, c.gid)
		}
	}
	for _, c := range [][2]string{{"nobody", ""}, {"game", "staff"}} {
		if _, _, err := resolveUser(c[0], c[1], passwd, groups); err == nil {
			t.Errorf("%s:%s resolved", c[0], c[1])
		}
	}
}
