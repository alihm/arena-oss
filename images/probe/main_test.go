package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReportsStartTime(t *testing.T) {
	started := time.Date(2026, 12, 9, 10, 11, 12, 345678901, time.UTC)
	h := handler(started)
	for range 2 { // the same time on every request: it is the process's, not the request's
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/anything", nil))
		if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("GET: %d %q", rr.Code, rr.Header().Get("Content-Type"))
		}
		var got struct{ StartedAt string }
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.StartedAt != "2026-12-09T10:11:12.345678901Z" {
			t.Fatalf("startedAt %q", got.StartedAt)
		}
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rr.Code)
	}
}

func TestServesHTTPAndUDP(t *testing.T) {
	httpPort, udpPort := freePort(t, "tcp"), freePort(t, "udp")
	ctx, cancel := context.WithCancel(context.Background())
	started := time.Now().UTC()
	done := make(chan error, 1)
	go func() { done <- run(ctx, started, httpPort, udpPort) }()

	var resp *http.Response
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if resp, err = http.Get("http://127.0.0.1:" + httpPort + "/"); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ StartedAt string }
	err = json.NewDecoder(resp.Body).Decode(&got)
	_ = resp.Body.Close()
	if err != nil || got.StartedAt != started.Format(time.RFC3339Nano) {
		t.Fatalf("startedAt %q, %v", got.StartedAt, err)
	}

	c, err := net.Dial("udp", "127.0.0.1:"+udpPort)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping 1")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if err != nil || string(buf[:n]) != "ping 1" {
		t.Fatalf("echo %q, %v", buf[:n], err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}

func freePort(t *testing.T, network string) string {
	t.Helper()
	var addr net.Addr
	if network == "tcp" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = ln.Addr()
		_ = ln.Close()
	} else {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = pc.LocalAddr()
		_ = pc.Close()
	}
	_, port, _ := net.SplitHostPort(addr.String())
	return port
}
