package mockagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// The driver API is how a test steers a mock agent that runs in its own container, as the conformance suite does
// (arena plan P1.2 T02, D11): it reads the observations, hands out allocations, asks for a restart, and makes calls
// from inside the app's network (port probes, control API calls), where the game's unpublished ports are reachable.
// It listens on the container's loopback only and is reached through `docker exec` (DockerExec), so nothing is
// published on the host and no firewall stands between the test and the agent.

// Driven is what the driver API steers: the mock agent, or a real agent in its driver mode (arena-oss agent,
// arena plan P1.2 T04), so the conformance suite runs a game against either.
type Driven interface {
	// Observed is everything the game did so far.
	Observed() Observations
	// CertSHA256 is the slot certificate's SHA-256 (hex), which clients pin; Secret the slot secret.
	CertSHA256() string
	Secret() string
	// Allocate hands m to the game, filling in what the agent adds (slot ID, contract, seq).
	Allocate(m agentapi.MatchContext) (agentapi.MatchContext, error)
	// RequestRestart asks the game to exit with code 0: after its match, or at once with now.
	RequestRestart(now bool) error
	// Seat is a seat token the agent accepts for playerID in matchID.
	Seat(matchID, playerID string) (string, error)
}

// SeatRequest asks for a seat token the agent accepts.
type SeatRequest struct {
	MatchID  string `json:"matchId"`
	PlayerID string `json:"playerId"`
}

// SeatReply is the seat token.
type SeatReply struct {
	Seat string `json:"seat"`
}

// RestartRequest asks the game to exit with code 0 (RequestRestart).
type RestartRequest struct {
	Now bool `json:"now"`
}

// ProbeRequest waits until every port of Host answers a TCP connection, for at most WithinMs.
type ProbeRequest struct {
	Host     string `json:"host"`
	Ports    []int  `json:"ports"`
	WithinMs int    `json:"withinMs"`
}

// CallRequest is an HTTP call the agent makes, with the slot secret when Secret is set.
type CallRequest struct {
	Method    string `json:"method"`
	URL       string `json:"url"`
	Secret    bool   `json:"secret"`
	Body      string `json:"body,omitempty"`
	TimeoutMs int    `json:"timeoutMs"`
}

// CallReply is how a CallRequest went: the answer, or the error and whether it was the timeout.
type CallReply struct {
	Status   int    `json:"status,omitempty"`
	Body     string `json:"body,omitempty"`
	Error    string `json:"error,omitempty"`
	TimedOut bool   `json:"timedOut,omitempty"`
	Ms       int64  `json:"ms"`
}

// CertReply is the slot certificate's SHA-256 (hex), which clients pin.
type CertReply struct {
	SHA256 string `json:"sha256"`
}

// probeEvery is how often a probe retries a port that does not answer yet.
const probeEvery = 200 * time.Millisecond

// Driver serves the mock agent's driver API.
func (a *Agent) Driver() http.Handler { return NewDriver(a) }

// Seat is the seat token the mock agent accepts by default: Seat(matchID, playerID).
func (a *Agent) Seat(matchID, playerID string) (string, error) { return Seat(matchID, playerID), nil }

// NewDriver serves the driver API for a.
func NewDriver(a Driven) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /observed", func(w http.ResponseWriter, _ *http.Request) { reply(w, a.Observed(), nil) })
	mux.HandleFunc("GET /cert", func(w http.ResponseWriter, _ *http.Request) { reply(w, CertReply{a.CertSHA256()}, nil) })
	mux.HandleFunc("POST /allocate", func(w http.ResponseWriter, r *http.Request) {
		var m agentapi.MatchContext
		if !decode(w, r, &m) {
			return
		}
		m, err := a.Allocate(m)
		reply(w, m, err)
	})
	mux.HandleFunc("POST /restart", func(w http.ResponseWriter, r *http.Request) {
		var req RestartRequest
		if decode(w, r, &req) {
			reply(w, struct{}{}, a.RequestRestart(req.Now))
		}
	})
	mux.HandleFunc("POST /probe", func(w http.ResponseWriter, r *http.Request) {
		var req ProbeRequest
		if !decode(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(req.WithinMs)*time.Millisecond)
		defer cancel()
		var res struct {
			Error string `json:"error,omitempty"`
		}
		if err := Probe(ctx, req.Host, req.Ports, probeEvery); err != nil {
			res.Error = err.Error()
		}
		reply(w, res, nil)
	})
	mux.HandleFunc("POST /call", func(w http.ResponseWriter, r *http.Request) {
		var req CallRequest
		if decode(w, r, &req) {
			reply(w, call(r.Context(), req, a.Secret()), nil)
		}
	})
	mux.HandleFunc("POST /seat", func(w http.ResponseWriter, r *http.Request) {
		var req SeatRequest
		if decode(w, r, &req) {
			seat, err := a.Seat(req.MatchID, req.PlayerID)
			reply(w, SeatReply{seat}, err)
		}
	})
	return mux
}

func call(ctx context.Context, req CallRequest, secret string) CallReply {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutMs)*time.Millisecond)
	defer cancel()
	var body io.Reader
	if req.Body != "" {
		body = strings.NewReader(req.Body)
	}
	hr, err := http.NewRequestWithContext(ctx, req.Method, req.URL, body)
	if err != nil {
		return CallReply{Error: err.Error()}
	}
	if req.Body != "" {
		hr.Header.Set("Content-Type", "application/json")
	}
	if req.Secret {
		hr.Header.Set("Authorization", "Bearer "+secret)
	}
	began := time.Now()
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		return CallReply{Error: err.Error(), TimedOut: ctx.Err() != nil, Ms: time.Since(began).Milliseconds()}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	out := CallReply{Status: resp.StatusCode, Body: string(b), Ms: time.Since(began).Milliseconds()}
	if err != nil {
		out.Error, out.TimedOut = err.Error(), ctx.Err() != nil
	}
	return out
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(v); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Remote is a client of a mock agent's driver API.
type Remote struct{ c *http.Client }

// NewRemote returns a client that opens each connection to the driver API with dial (see DockerExec).
func NewRemote(dial func(ctx context.Context) (net.Conn, error)) *Remote {
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	return &Remote{c: &http.Client{Transport: t}}
}

// Close closes the idle connections.
func (r *Remote) Close() { r.c.CloseIdleConnections() }

func (r *Remote) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://driver"+path, body)
	if err != nil {
		return err
	}
	resp, err := r.c.Do(req)
	if err != nil {
		return fmt.Errorf("mockagent driver %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		return fmt.Errorf("mockagent driver %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Observed returns everything the agent observed so far.
func (r *Remote) Observed(ctx context.Context) (Observations, error) {
	var o Observations
	err := r.do(ctx, http.MethodGet, "/observed", nil, &o)
	return o, err
}

// CertSHA256 returns the slot certificate's SHA-256 (hex).
func (r *Remote) CertSHA256(ctx context.Context) (string, error) {
	var c CertReply
	err := r.do(ctx, http.MethodGet, "/cert", nil, &c)
	return c.SHA256, err
}

// Allocate hands m to the game, as Agent.Allocate.
func (r *Remote) Allocate(ctx context.Context, m agentapi.MatchContext) (agentapi.MatchContext, error) {
	var out agentapi.MatchContext
	err := r.do(ctx, http.MethodPost, "/allocate", m, &out)
	return out, err
}

// Seat returns a seat token the agent accepts for playerID in matchID. A driver without the seat endpoint (a mock
// agent before 0.3.0) gets Seat's.
func (r *Remote) Seat(ctx context.Context, matchID, playerID string) (string, error) {
	var out SeatReply
	err := r.do(ctx, http.MethodPost, "/seat", SeatRequest{matchID, playerID}, &out)
	if err != nil && strings.Contains(err.Error(), "404") {
		return Seat(matchID, playerID), nil
	}
	return out.Seat, err
}

// RequestRestart asks the game to exit with code 0, as Agent.RequestRestart.
func (r *Remote) RequestRestart(ctx context.Context, now bool) error {
	return r.do(ctx, http.MethodPost, "/restart", RestartRequest{Now: now}, &struct{}{})
}

// Probe waits, from the agent's container, until every port of host answers a TCP connection, for at most within.
func (r *Remote) Probe(ctx context.Context, host string, ports []int, within time.Duration) error {
	var res struct {
		Error string `json:"error"`
	}
	if err := r.do(ctx, http.MethodPost, "/probe", ProbeRequest{host, ports, int(within.Milliseconds())}, &res); err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

// Call makes an HTTP call from the agent's container.
func (r *Remote) Call(ctx context.Context, req CallRequest) (CallReply, error) {
	var out CallReply
	err := r.do(ctx, http.MethodPost, "/call", req, &out)
	return out, err
}

// DockerExec returns a dial function for NewRemote: each connection is `docker exec -i <container> <binary> pipe
// <addr>`, whose standard input and output carry the bytes to and from addr inside the container (Pipe).
func DockerExec(docker, container, binary, addr string) func(ctx context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		cmd := exec.Command(docker, "exec", "-i", container, binary, "pipe", addr)
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return &execConn{cmd: cmd, in: in, out: out}, nil
	}
}

// execConn is a connection over a process's standard input and output.
type execConn struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  io.ReadCloser
	once sync.Once
}

func (c *execConn) Read(b []byte) (int, error)  { return c.out.Read(b) }
func (c *execConn) Write(b []byte) (int, error) { return c.in.Write(b) }
func (c *execConn) Close() error {
	c.once.Do(func() {
		_ = c.in.Close()
		_ = c.cmd.Process.Kill()
		go func() { _ = c.cmd.Wait() }()
	})
	return nil
}
func (c *execConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (c *execConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (c *execConn) SetDeadline(time.Time) error      { return nil }
func (c *execConn) SetReadDeadline(time.Time) error  { return nil }
func (c *execConn) SetWriteDeadline(time.Time) error { return nil }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "docker-exec" }

// Pipe connects to addr and copies in to the connection and the connection to out, until either side ends: the
// other end of DockerExec.
func Pipe(addr string, in io.Reader, out io.Writer) error {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	done := make(chan error, 2)
	go func() { _, err := io.Copy(conn, in); done <- err }()
	go func() { _, err := io.Copy(out, conn); done <- err }()
	return <-done
}

// Socket is a listening socket: TCP in state LISTEN, or a bound UDP socket.
type Socket struct {
	Proto string `json:"proto"` // tcp or udp
	IP    string `json:"ip"`
	Port  int    `json:"port"`
}

// Wildcard reports whether the socket listens on every address (0.0.0.0 or ::).
func (s Socket) Wildcard() bool { ip := net.ParseIP(s.IP); return ip != nil && ip.IsUnspecified() }

// Kernel socket states in /proc/net (include/net/tcp_states.h): TCP_LISTEN, and TCP_CLOSE for a bound UDP socket.
const (
	stateListen = "0A"
	stateClose  = "07"
)

// Listening lists the listening sockets of the network namespace whose /proc/net is procNet. A container started with
// `--network container:<game>` sees the game's sockets there, whatever the game's image holds.
func Listening(procNet string) ([]Socket, error) {
	var out []Socket
	for _, f := range []struct{ file, proto, state string }{
		{"tcp", "tcp", stateListen}, {"tcp6", "tcp", stateListen}, {"udp", "udp", stateClose}, {"udp6", "udp", stateClose},
	} {
		b, err := os.ReadFile(filepath.Join(procNet, f.file))
		if errors.Is(err, os.ErrNotExist) {
			continue // no IPv6 in this namespace
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Scan() // the header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 4 || fields[3] != f.state {
				continue
			}
			ip, port, err := parseProcAddr(fields[1])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.file, err)
			}
			out = append(out, Socket{Proto: f.proto, IP: ip.String(), Port: port})
		}
	}
	return out, nil
}

// parseProcAddr reads /proc/net's "ADDR:PORT": the address in hex as 32-bit words in host (little-endian) order, the
// port in hex.
func parseProcAddr(s string) (net.IP, int, error) {
	a, p, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, fmt.Errorf("address %q", s)
	}
	raw, err := hex.DecodeString(a)
	if err != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return nil, 0, fmt.Errorf("address %q", s)
	}
	for i := 0; i < len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	port, err := strconv.ParseUint(p, 16, 16)
	if err != nil {
		return nil, 0, fmt.Errorf("port %q", s)
	}
	return net.IP(raw), int(port), nil
}
