package mockgame

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// Players join over the game's ports (Config.Joins "clients"): each port serves one mockwire transport. A join is
// checked with the agent (players/joined) and the player is counted in the room while connected; when the match
// ends, every admitted player gets mockwire.Reply{Ended: true}.

// maxMessage caps one join message.
const maxMessage = 4096

// readHeader bounds reading an HTTP request's headers on the WebSocket and WebTransport ports.
const readHeader = 10 * time.Second

// admit asks the agent about j and, when admitted (or when the game ignores the verdict), counts the player in the
// room. It returns the reply and the match's end, which closes when the match is over (nil when refused).
func (g *Game) admit(ctx context.Context, j mockwire.Join) (mockwire.Reply, <-chan struct{}) {
	g.mu.Lock()
	r := g.room
	g.mu.Unlock()
	if r == nil || r.Match.MatchId != j.MatchID {
		return mockwire.Reply{Reason: mockwire.NoMatch}, nil
	}
	resp, err := g.agent.PlayerJoinedWithResponse(ctx, agentapi.PlayerJoined{MatchId: j.MatchID, PlayerId: j.PlayerID, Seat: j.Seat})
	if err != nil || resp.JSON200 == nil {
		return mockwire.Reply{Reason: "agent_unreachable"}, nil
	}
	v := *resp.JSON200
	if !v.Ok && !g.cfg.Misbehave.IgnoreJoinVerdict {
		reason := "refused"
		if v.Reason != nil {
			reason = *v.Reason
		}
		return mockwire.Reply{Reason: reason}, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room != r { // the match ended meanwhile
		return mockwire.Reply{Reason: mockwire.NoMatch}, nil
	}
	if !slices.Contains(r.Players, j.PlayerID) {
		r.Players = append(r.Players, j.PlayerID)
		slices.Sort(r.Players)
	}
	return mockwire.Reply{Ok: true}, r.done
}

// leave stops counting a player who disconnected before the match ended.
func (g *Game) leave(matchID, playerID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.room != nil && g.room.Match.MatchId == matchID {
		g.room.Players = slices.DeleteFunc(g.room.Players, func(p string) bool { return p == playerID })
	}
}

// serveTransport serves port's transport on addr.
func (g *Game) serveTransport(transport, addr string) error {
	switch transport {
	case mockwire.UDP:
		return g.serveUDP(addr)
	case mockwire.TCP:
		return g.serveTCP(addr)
	case mockwire.WebSocket:
		return g.serveWebSocket(addr)
	case mockwire.QUIC:
		return g.serveQUIC(addr)
	case mockwire.WebTransport:
		return g.serveWebTransport(addr)
	}
	return fmt.Errorf("mockgame: no transport %q", transport)
}

// stream is a join over a stream: one line of JSON each way, then the end of the match or the client leaving.
func (g *Game) stream(rw io.ReadWriteCloser) {
	defer func() { _ = rw.Close() }()
	r := bufio.NewReaderSize(io.LimitReader(rw, maxMessage), maxMessage)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var j mockwire.Join
	if json.Unmarshal(line, &j) != nil {
		return
	}
	reply, done := g.admit(context.Background(), j)
	if writeLine(rw, reply) != nil || done == nil {
		return
	}
	gone := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, rw); close(gone) }() // the client hanging up
	select {
	case <-done:
		_ = writeLine(rw, mockwire.Reply{Ok: true, Ended: true})
	case <-gone:
		g.leave(j.MatchID, j.PlayerID)
	}
}

func writeLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func (g *Game) serveTCP(addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	g.listener = append(g.listener, l)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go g.stream(c)
		}
	}()
	return nil
}

// serveUDP takes a Join per datagram and answers to its sender; an admitted sender gets the end of the match.
func (g *Game) serveUDP(addr string) error {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	g.listener = append(g.listener, pc)
	send := func(to net.Addr, v any) {
		if b, err := json.Marshal(v); err == nil {
			_, _ = pc.WriteTo(b, to)
		}
	}
	go func() {
		buf := make([]byte, maxMessage)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var j mockwire.Join
			if json.Unmarshal(buf[:n], &j) != nil {
				continue
			}
			go func() {
				reply, done := g.admit(context.Background(), j)
				send(from, reply)
				if done != nil {
					<-done // UDP has no hang-up: the player counts until the match ends
					send(from, mockwire.Reply{Ok: true, Ended: true})
				}
			}()
		}
	}()
	return nil
}

func (g *Game) serveWebSocket(addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(mockwire.Path, func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // any origin: a test port
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(maxMessage)
		ctx := r.Context()
		var j mockwire.Join
		if _, b, err := c.Read(ctx); err != nil || json.Unmarshal(b, &j) != nil {
			return
		}
		reply, done := g.admit(ctx, j)
		if writeWS(ctx, c, reply) != nil || done == nil {
			return
		}
		gone := c.CloseRead(context.Background())
		select {
		case <-done:
			_ = writeWS(ctx, c, mockwire.Reply{Ok: true, Ended: true})
			_ = c.Close(websocket.StatusNormalClosure, "match ended")
		case <-gone.Done():
			g.leave(j.MatchID, j.PlayerID)
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: readHeader}
	g.listener = append(g.listener, srv)
	go func() { _ = srv.Serve(l) }()
	return nil
}

func writeWS(ctx context.Context, c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Write(ctx, websocket.MessageText, b)
}

func (g *Game) tlsDir() string { return filepath.Join(g.cfg.DataDir, ".arena", "tls") }

func (g *Game) serveQUIC(addr string) error {
	tc, err := mockwire.ServerTLS(g.tlsDir(), mockwire.ALPN)
	if err != nil {
		return err
	}
	l, err := quic.ListenAddr(addr, tc, &quic.Config{})
	if err != nil {
		return err
	}
	g.listener = append(g.listener, l)
	go func() {
		for {
			conn, err := l.Accept(context.Background())
			if err != nil {
				return
			}
			go func() {
				s, err := conn.AcceptStream(context.Background())
				if err != nil {
					_ = conn.CloseWithError(0, "no stream")
					return
				}
				g.stream(&quicStream{s: s, conn: conn})
			}()
		}
	}()
	return nil
}

// hangUp is how long the game keeps a connection after its last message, for the client to read it and hang up:
// closing a QUIC connection at once would drop what is still unsent.
const hangUp = 5 * time.Second

// quicStream ends its stream, then closes the connection once the client has hung up (or after hangUp).
type quicStream struct {
	s    *quic.Stream
	conn *quic.Conn
}

func (q *quicStream) Read(b []byte) (int, error)  { return q.s.Read(b) }
func (q *quicStream) Write(b []byte) (int, error) { return q.s.Write(b) }
func (q *quicStream) Close() error {
	err := q.s.Close()
	go func() {
		select {
		case <-q.conn.Context().Done():
		case <-time.After(hangUp):
		}
		_ = q.conn.CloseWithError(0, "")
	}()
	return err
}

func (g *Game) serveWebTransport(addr string) error {
	tc, err := mockwire.ServerTLS(g.tlsDir(), http3.NextProtoH3)
	if err != nil {
		return err
	}
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	s := &webtransport.Server{H3: &http3.Server{TLSConfig: tc},
		CheckOrigin: func(*http.Request) bool { return true }} // any origin: a test port
	mux := http.NewServeMux()
	mux.HandleFunc(mockwire.Path, func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.Upgrade(w, r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		st, err := sess.AcceptStream(r.Context())
		if err != nil {
			_ = sess.CloseWithError(0, "no stream")
			return
		}
		g.stream(&wtStream{s: st, sess: sess})
	})
	s.H3.Handler = mux
	webtransport.ConfigureHTTP3Server(s.H3)
	g.listener = append(g.listener, closers{s, udp})
	go func() { _ = s.Serve(udp) }()
	return nil
}

// wtStream closes its session with the stream.
type wtStream struct {
	s    *webtransport.Stream
	sess *webtransport.Session
}

func (w *wtStream) Read(b []byte) (int, error)  { return w.s.Read(b) }
func (w *wtStream) Write(b []byte) (int, error) { return w.s.Write(b) }
func (w *wtStream) Close() error {
	err := w.s.Close()
	go func() {
		select {
		case <-w.sess.Context().Done():
		case <-time.After(hangUp):
		}
		_ = w.sess.CloseWithError(0, "")
	}()
	return err
}

type closers []io.Closer

func (c closers) Close() error {
	var errs []error
	for _, x := range c {
		errs = append(errs, x.Close())
	}
	return errors.Join(errs...)
}
