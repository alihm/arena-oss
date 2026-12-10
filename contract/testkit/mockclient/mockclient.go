// Package mockclient is a player of the mock game (contract/testkit/mockgame): it joins a match over any mockwire
// transport, as a build's test client joins its game for the conformance suite (arena plan P1.2 D14), and waits for
// the match to end.
package mockclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"

	"github.com/runonflux/arena-oss/contract/testkit/mockwire"
)

// Target is where and how to join.
type Target struct {
	Transport string // a mockwire transport
	Host      string
	Port      int
	Pin       string // the slot certificate's SHA-256 (hex), for QUIC and WebTransport
}

// attempt bounds one try to connect and get a verdict; retry is the pause before the next.
const (
	attempt = 3 * time.Second
	retry   = 250 * time.Millisecond
)

// Session is a joined player's connection.
type Session struct {
	c conn
}

// conn is one transport's connection.
type conn interface {
	send(ctx context.Context, j mockwire.Join) error
	recv(ctx context.Context) (mockwire.Reply, error)
	close()
}

// Join joins t with j: it retries while the game cannot be reached or has no such match yet, until ctx ends, and
// returns the game's verdict. An admitted player gets a Session; a refused one only the reply.
func Join(ctx context.Context, t Target, j mockwire.Join) (*Session, mockwire.Reply, error) {
	var last error
	for {
		c, reply, err := try(ctx, t, j)
		switch {
		case err == nil && reply.Ok:
			return &Session{c: c}, reply, nil
		case err == nil && reply.Reason != mockwire.NoMatch:
			c.close()
			return nil, reply, nil
		case err == nil:
			c.close()
			last = errors.New("the game has no such match yet")
		default:
			last = err
		}
		select {
		case <-ctx.Done():
			return nil, mockwire.Reply{}, fmt.Errorf("mockclient: no verdict: %w (last: %v)", ctx.Err(), last)
		case <-time.After(retry):
		}
	}
}

func try(ctx context.Context, t Target, j mockwire.Join) (conn, mockwire.Reply, error) {
	actx, cancel := context.WithTimeout(ctx, attempt)
	defer cancel()
	c, err := dial(actx, t)
	if err != nil {
		return nil, mockwire.Reply{}, err
	}
	if err := c.send(actx, j); err != nil {
		c.close()
		return nil, mockwire.Reply{}, err
	}
	reply, err := c.recv(actx)
	if err != nil {
		c.close()
		return nil, mockwire.Reply{}, err
	}
	return c, reply, nil
}

// Wait waits for the game to end the match, or ctx.
func (s *Session) Wait(ctx context.Context) error {
	for {
		r, err := s.c.recv(ctx)
		if err != nil {
			return err
		}
		if r.Ended {
			return nil
		}
	}
}

// Close hangs up.
func (s *Session) Close() { s.c.close() }

func dial(ctx context.Context, t Target) (conn, error) {
	addr := net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
	switch t.Transport {
	case mockwire.TCP:
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		return newLines(c, c.Close), nil
	case mockwire.UDP:
		var d net.Dialer
		c, err := d.DialContext(ctx, "udp", addr)
		if err != nil {
			return nil, err
		}
		return &udpConn{c: c}, nil
	case mockwire.WebSocket:
		c, _, err := websocket.Dial(ctx, "ws://"+addr+mockwire.Path, nil) //nolint:bodyclose // closed by websocket.Dial
		if err != nil {
			return nil, err
		}
		return &wsConn{c: c}, nil
	case mockwire.QUIC:
		qc, err := quic.DialAddr(ctx, addr, mockwire.ClientTLS(t.Pin, mockwire.ALPN), &quic.Config{})
		if err != nil {
			return nil, err
		}
		s, err := qc.OpenStreamSync(ctx)
		if err != nil {
			_ = qc.CloseWithError(0, "")
			return nil, err
		}
		return newLines(s, func() error { _ = s.Close(); return qc.CloseWithError(0, "") }), nil
	case mockwire.WebTransport:
		tr := &webtransport.Transport{TLSClientConfig: mockwire.ClientTLS(t.Pin, http3.NextProtoH3)}
		_, sess, err := tr.Dial(ctx, "https://"+addr+mockwire.Path, nil) //nolint:bodyclose // the body is the session: closing it ends the session
		if err != nil {
			_ = tr.Close()
			return nil, err
		}
		s, err := sess.OpenStreamSync(ctx)
		if err != nil {
			_ = sess.CloseWithError(0, "")
			_ = tr.Close()
			return nil, err
		}
		return newLines(s, func() error { _ = s.Close(); _ = sess.CloseWithError(0, ""); return tr.Close() }), nil
	}
	return nil, fmt.Errorf("mockclient: no transport %q", t.Transport)
}

// lines is a stream with one JSON message per line.
type lines struct {
	w       io.Writer
	r       *bufio.Reader
	closeFn func() error
}

func newLines(rw io.ReadWriter, closeFn func() error) *lines {
	return &lines{w: rw, r: bufio.NewReader(rw), closeFn: closeFn}
}

func (l *lines) send(_ context.Context, j mockwire.Join) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = l.w.Write(append(b, '\n'))
	return err
}

// recv reads a line; ctx ending closes the stream, which ends the read.
func (l *lines) recv(ctx context.Context) (mockwire.Reply, error) {
	stop := context.AfterFunc(ctx, func() { _ = l.closeFn() })
	defer stop()
	line, err := l.r.ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return mockwire.Reply{}, ctx.Err()
		}
		return mockwire.Reply{}, err
	}
	var r mockwire.Reply
	return r, json.Unmarshal(line, &r)
}

func (l *lines) close() { _ = l.closeFn() }

// udpConn sends the join again while no verdict has come, since a datagram may be lost.
type udpConn struct {
	c       net.Conn
	join    []byte // resent until the verdict
	replied bool
}

// udpResend is how long the client waits for a verdict before sending the join again.
const udpResend = 500 * time.Millisecond

func (u *udpConn) send(_ context.Context, j mockwire.Join) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	u.join = b
	_, err = u.c.Write(b)
	return err
}

func (u *udpConn) recv(ctx context.Context) (mockwire.Reply, error) {
	buf := make([]byte, 4096)
	for {
		deadline, _ := ctx.Deadline()
		if !u.replied && (deadline.IsZero() || time.Until(deadline) > udpResend) {
			deadline = time.Now().Add(udpResend)
		}
		stop := context.AfterFunc(ctx, func() { _ = u.c.SetReadDeadline(time.Now()) })
		_ = u.c.SetReadDeadline(deadline)
		n, err := u.c.Read(buf)
		stop()
		var ne net.Error
		switch {
		case ctx.Err() != nil:
			return mockwire.Reply{}, ctx.Err()
		case err != nil && errors.As(err, &ne) && ne.Timeout() && !u.replied:
			if _, err := u.c.Write(u.join); err != nil {
				return mockwire.Reply{}, err
			}
			continue
		case err != nil:
			return mockwire.Reply{}, err
		}
		u.replied = true
		var r mockwire.Reply
		return r, json.Unmarshal(buf[:n], &r)
	}
}

func (u *udpConn) close() { _ = u.c.Close() }

type wsConn struct{ c *websocket.Conn }

func (w *wsConn) send(ctx context.Context, j mockwire.Join) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return w.c.Write(ctx, websocket.MessageText, b)
}

func (w *wsConn) recv(ctx context.Context) (mockwire.Reply, error) {
	_, b, err := w.c.Read(ctx)
	if err != nil {
		return mockwire.Reply{}, err
	}
	var r mockwire.Reply
	return r, json.Unmarshal(b, &r)
}

func (w *wsConn) close() { _ = w.c.CloseNow() }
