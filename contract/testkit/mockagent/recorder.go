package mockagent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// Recorder builds Observations from the agent API traffic of any agent: wrap an agent's handler with Wrap, and the
// driver API serves what the game did as the mock agent records it. A real agent in its driver mode uses it, so the
// conformance suite judges the game the same way whichever agent stands beside it (arena plan P1.2 T04).
type Recorder struct {
	mu  sync.Mutex
	obs Observations
}

// Observed returns a copy of everything recorded so far.
func (r *Recorder) Observed() Observations {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := r.obs
	o.Hellos = append(o.Hellos[:0:0], o.Hellos...)
	o.HelloRaw = append(o.HelloRaw[:0:0], o.HelloRaw...)
	o.Readies = append(o.Readies[:0:0], o.Readies...)
	o.Taken = append(o.Taken[:0:0], o.Taken...)
	o.Heartbeats = append(o.Heartbeats[:0:0], o.Heartbeats...)
	o.Joins = append(o.Joins[:0:0], o.Joins...)
	o.Lefts = append(o.Lefts[:0:0], o.Lefts...)
	o.Ended = append(o.Ended[:0:0], o.Ended...)
	o.Logs = append(o.Logs[:0:0], o.Logs...)
	o.Events = append(o.Events[:0:0], o.Events...)
	o.Capacity = append(o.Capacity[:0:0], o.Capacity...)
	return o
}

func (r *Recorder) note(f func(*Observations)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(&r.obs)
}

// capture keeps a copy of what a handler writes.
type capture struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (c *capture) WriteHeader(status int) {
	c.status = status
	c.ResponseWriter.WriteHeader(status)
}

func (c *capture) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	c.body.Write(b)
	return c.ResponseWriter.Write(b)
}

// Wrap records every call next serves under /v1.
func (r *Recorder) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		in, err := io.ReadAll(io.LimitReader(req.Body, maxBody))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(in))
		at := time.Now()
		c := &capture{ResponseWriter: w}
		next.ServeHTTP(c, req)
		r.record(req.Method+" "+req.URL.Path, in, c.status, c.body.Bytes(), at)
	})
}

func (r *Recorder) record(call string, in []byte, status int, out []byte, at time.Time) {
	ok := status >= http.StatusOK && status < http.StatusMultipleChoices
	switch call {
	case "POST /v1/hello":
		var h agentapi.Hello
		_ = json.Unmarshal(in, &h)
		var rep agentapi.HelloReply
		level := 0
		if status == http.StatusOK && json.Unmarshal(out, &rep) == nil {
			level = rep.Level
		}
		r.note(func(o *Observations) {
			o.HelloRaw = append(o.HelloRaw, json.RawMessage(bytes.Clone(in)))
			o.Hellos = append(o.Hellos, Timed[agentapi.Hello]{at, h})
			o.Level = level
		})
	case "POST /v1/ready":
		var b agentapi.Ready
		_ = json.Unmarshal(in, &b)
		r.note(func(o *Observations) { o.Readies = append(o.Readies, Timed[agentapi.Ready]{at, b}) })
	case "GET /v1/allocation":
		var m agentapi.MatchContext
		if status == http.StatusOK && json.Unmarshal(out, &m) == nil {
			r.note(func(o *Observations) { o.Taken = append(o.Taken, Timed[string]{time.Now(), m.MatchId}) })
		}
	case "POST /v1/heartbeat":
		var b agentapi.Heartbeat
		if json.Unmarshal(in, &b) == nil {
			r.note(func(o *Observations) { o.Heartbeats = append(o.Heartbeats, Timed[agentapi.Heartbeat]{at, b}) })
		}
	case "POST /v1/players/joined":
		var j Join
		if json.Unmarshal(in, &j.Request) == nil && json.Unmarshal(out, &j.Verdict) == nil {
			r.note(func(o *Observations) { o.Joins = append(o.Joins, Timed[Join]{at, j}) })
		}
	case "POST /v1/players/left":
		var b agentapi.PlayerLeft
		if json.Unmarshal(in, &b) == nil {
			r.note(func(o *Observations) { o.Lefts = append(o.Lefts, Timed[agentapi.PlayerLeft]{at, b}) })
		}
	case "POST /v1/match/ended":
		var b agentapi.MatchEnded
		if ok && json.Unmarshal(in, &b) == nil {
			r.note(func(o *Observations) { o.Ended = append(o.Ended, Timed[agentapi.MatchEnded]{at, b}) })
		}
	case "POST /v1/logs":
		var lines []agentapi.LogLine
		sc := bufio.NewScanner(bytes.NewReader(in))
		for sc.Scan() {
			var l agentapi.LogLine
			if json.Unmarshal(sc.Bytes(), &l) == nil {
				lines = append(lines, l)
			}
		}
		r.note(func(o *Observations) { o.Logs = append(o.Logs, lines...) })
	case "POST /v1/events":
		var evs []agentapi.Event
		if ok && json.Unmarshal(in, &evs) == nil {
			r.note(func(o *Observations) { o.Events = append(o.Events, evs...) })
		}
	case "POST /v1/capacity":
		var b agentapi.Capacity
		if json.Unmarshal(in, &b) == nil {
			r.note(func(o *Observations) { o.Capacity = append(o.Capacity, Timed[agentapi.Capacity]{at, b}) })
		}
	}
}
