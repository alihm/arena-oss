// Package beacon is the agent's latency beacon (FluxArena Architecture › The agent, step 10; arena plan P1.2 T05):
// it answers a UDP datagram of MinSize to MaxSize bytes, a client's nonce, with the same bytes, and nothing else.
// A reply is never larger than its request, and each source address gets a token bucket, so the beacon cannot
// amplify a flood reflected off it (Architecture › Security: the beacon answers only same-size echoes, rate-limited
// per source).
package beacon

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

// The sizes of a nonce the beacon answers: the protocol, not a setting.
const (
	MinSize = 8
	MaxSize = 64
)

// Limits gives the rate (echoes per second per source) and the burst in force; it is read for each datagram, so a
// new setting applies at once.
type Limits func() (rate, burst int)

// maxSources bounds the sources the beacon remembers; a new source over it waits for idle ones to be forgotten.
const maxSources = 1 << 16

// Beacon answers echoes on one UDP socket.
type Beacon struct {
	conn   *net.UDPConn
	limits Limits
	now    func() time.Time

	mu      sync.Mutex
	sources map[netip.Addr]*bucket
	swept   time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// Listen opens the beacon's socket at addr (":7080" in a slot).
func Listen(addr string, limits Limits) (*Beacon, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	c, err := net.ListenUDP("udp", ua)
	if err != nil {
		return nil, err
	}
	return &Beacon{conn: c, limits: limits, now: time.Now, sources: map[netip.Addr]*bucket{}}, nil
}

// Addr is the socket's address.
func (b *Beacon) Addr() net.Addr { return b.conn.LocalAddr() }

// Serve answers until ctx ends.
func (b *Beacon) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = b.conn.Close()
	}()
	buf := make([]byte, MaxSize+1) // one byte more shows an oversized datagram
	for {
		n, from, err := b.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		if n < MinSize || n > MaxSize || !b.allow(from.Addr().Unmap()) {
			continue
		}
		_, _ = b.conn.WriteToUDPAddrPort(buf[:n], from)
	}
}

// allow takes a token from src's bucket.
func (b *Beacon) allow(src netip.Addr) bool {
	rate, burst := b.limits()
	if rate <= 0 || burst <= 0 {
		return false
	}
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Sub(b.swept) >= time.Minute { // forget sources whose bucket is full again
		for a, k := range b.sources {
			if now.Sub(k.at).Seconds()*float64(rate) >= float64(burst) {
				delete(b.sources, a)
			}
		}
		b.swept = now
	}
	k := b.sources[src]
	if k == nil {
		if len(b.sources) >= maxSources {
			return false
		}
		k = &bucket{tokens: float64(burst), at: now}
		b.sources[src] = k
	}
	k.tokens = min(float64(burst), k.tokens+now.Sub(k.at).Seconds()*float64(rate))
	k.at = now
	if k.tokens < 1 {
		return false
	}
	k.tokens--
	return true
}
