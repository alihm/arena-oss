package beacon

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"
)

func serve(t *testing.T, rate, burst int) *Beacon {
	t.Helper()
	b, err := Listen("0.0.0.0:0", func() (int, int) { return rate, burst })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = b.Serve(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return b
}

// client is one source: a socket from ip (another loopback address is another source).
func client(t *testing.T, b *Beacon, ip string) *net.UDPConn {
	t.Helper()
	port := b.Addr().(*net.UDPAddr).Port
	c, err := net.DialUDP("udp", &net.UDPAddr{IP: net.ParseIP(ip)}, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// replies sends each datagram and counts the replies, checking each is the bytes it answers.
func replies(t *testing.T, c *net.UDPConn, datagrams ...[]byte) int {
	t.Helper()
	for _, d := range datagrams {
		if _, err := c.Write(d); err != nil {
			t.Fatal(err)
		}
	}
	got := 0
	buf := make([]byte, 2048)
	for {
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, err := c.Read(buf)
		if err != nil {
			return got
		}
		if n < MinSize || n > MaxSize || !bytes.HasPrefix(buf[:n], []byte("nonce")) {
			t.Errorf("a reply of %d bytes: %q", n, buf[:n])
		}
		got++
	}
}

func nonce(size int) []byte {
	return append([]byte("nonce"), bytes.Repeat([]byte{'x'}, size-len("nonce"))...)
}

// TestBeaconNoAmplification (arena plan P1.2 T05): the beacon answers a nonce with exactly its bytes, ignores
// datagrams outside MinSize..MaxSize, and answers each source at most its burst at once, while another source is
// still answered.
func TestBeaconNoAmplification(t *testing.T) {
	b := serve(t, 1, 5)
	// It listens on every address, so each loopback address reaches it as its own source.
	c := client(t, b, "127.0.0.1")
	if _, err := c.Write(nonce(16)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := c.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], nonce(16)) {
		t.Fatalf("echo: %q, %v", buf[:n], err)
	}
	if got := replies(t, c, []byte("short"), nonce(MaxSize+1), make([]byte, 1400), nonce(MinSize-1)); got != 0 {
		t.Errorf("%d replies to datagrams outside %d..%d bytes", got, MinSize, MaxSize)
	}
	flood := make([][]byte, 50)
	for i := range flood {
		flood[i] = nonce(MaxSize)
	}
	if got := replies(t, c, flood...); got > 5 {
		t.Errorf("%d replies to a flood of 50 from one source; the burst is 5 (and 1 was spent)", got)
	}
	if got := replies(t, client(t, b, "127.0.0.2"), nonce(MinSize)); got != 1 {
		t.Errorf("another source got %d replies, want 1", got)
	}
}

// TestBeaconLimitsLive: the limits are read for each datagram, and a zero rate silences the beacon.
func TestBeaconLimitsLive(t *testing.T) {
	rate := 0
	b, err := Listen("127.0.0.1:0", func() (int, int) { return rate, 3 })
	if err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return time.Unix(0, 0) }
	if b.allow(b.Addr().(*net.UDPAddr).AddrPort().Addr()) {
		t.Error("allowed with rate 0")
	}
	rate = 10
	if !b.allow(b.Addr().(*net.UDPAddr).AddrPort().Addr()) {
		t.Error("refused with rate 10")
	}
	_ = b.conn.Close()
}
