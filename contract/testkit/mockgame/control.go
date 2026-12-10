package mockgame

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/controlapi"
)

// serveControl serves the control API on ControlPort (all interfaces, as on the bridge network), behind the slot
// secret check.
func (g *Game) serveControl() error {
	addr := net.JoinHostPort(g.cfg.Host, strconv.Itoa(g.ControlPort()))
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	h := controlapi.HandlerFromMuxWithBaseURL(controlapi.NewStrictHandler(&control{g: g}, nil), http.NewServeMux(), "/v1")
	g.control = &http.Server{Handler: g.authorize(h), ReadHeaderTimeout: time.Minute}
	go func() { _ = g.control.Serve(l) }()
	return nil
}

// secret returns the slot secret: Config.Secret, else .arena/secret, read at each call because the agent writes it.
func (g *Game) secret() string {
	if g.cfg.Secret != "" {
		return g.cfg.Secret
	}
	b, err := os.ReadFile(g.arena("secret"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// authorize answers 401 to a call without the slot secret, and delays answers with SlowControl.
func (g *Game) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d := g.cfg.Misbehave.SlowControl; d > 0 {
			time.Sleep(d)
		}
		want := g.secret()
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !g.cfg.Misbehave.NoAuth && (!ok || want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"the slot secret is required"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// control implements the control API over the game's state.
type control struct{ g *Game }

func ctlError(code, msg string) controlapi.Error {
	var e controlapi.Error
	e.Error.Code, e.Error.Message = code, msg
	return e
}

// serves reports whether the game declared capability c.
func (c *control) serves(cap string) bool { return slices.Contains(c.g.caps, cap) }

func notServed(cap string) controlapi.Error {
	return ctlError("not_served", "this game does not serve "+cap)
}

// withRoom runs f on the room named id, under the lock, or reports that there is none.
func (c *control) withRoom(id string, f func(*room)) error {
	c.g.mu.Lock()
	defer c.g.mu.Unlock()
	if c.g.room == nil || c.g.room.ID != id {
		return errNoRoom
	}
	f(c.g.room)
	return nil
}

func (c *control) end(reason string) {
	select {
	case c.g.endRoom <- reason:
	default:
	}
}

func (c *control) GetHealth(context.Context, controlapi.GetHealthRequestObject) (controlapi.GetHealthResponseObject, error) {
	c.g.mu.Lock()
	defer c.g.mu.Unlock()
	rooms, players := 0, 0
	if c.g.room != nil {
		rooms, players = 1, len(c.g.room.Players)
	}
	status := controlapi.Ok
	if c.g.cfg.Misbehave.BadHealth {
		status = "fine"
	}
	tick := float32(1)
	return controlapi.GetHealth200JSONResponse{Status: status, Rooms: &rooms, Players: &players, TickMsP99: &tick}, nil
}

func (c *control) Drain(_ context.Context, req controlapi.DrainRequestObject) (controlapi.DrainResponseObject, error) {
	if c.g.cfg.Misbehave.IgnoreDrain {
		return controlapi.Drain202Response{}, nil
	}
	c.g.mu.Lock()
	c.g.draining = true
	c.g.mu.Unlock()
	deadline := time.Duration(req.Body.DeadlineS) * time.Second
	time.AfterFunc(deadline, func() { c.end("drained") })
	return controlapi.Drain202Response{}, nil
}

func (c *control) CancelDrain(context.Context, controlapi.CancelDrainRequestObject) (controlapi.CancelDrainResponseObject, error) {
	c.g.mu.Lock()
	c.g.draining = false
	c.g.mu.Unlock()
	return controlapi.CancelDrain204Response{}, nil
}

func (c *control) Restart(_ context.Context, req controlapi.RestartRequestObject) (controlapi.RestartResponseObject, error) {
	c.g.mu.Lock()
	defer c.g.mu.Unlock()
	c.g.restartAfter = true
	if req.Body.Now != nil && *req.Body.Now && !c.g.stopped {
		c.g.stopped = true
		close(c.g.restartNow)
	}
	return controlapi.Restart202Response{}, nil
}

func (c *control) ListRooms(context.Context, controlapi.ListRoomsRequestObject) (controlapi.ListRoomsResponseObject, error) {
	c.g.mu.Lock()
	defer c.g.mu.Unlock()
	rooms := controlapi.ListRooms200JSONResponse{}
	if r := c.g.room; r != nil {
		state, players, match, started := "running", len(r.Players), r.Match.MatchId, r.Match.AllocatedAt
		if r.Paused {
			state = "paused"
		}
		rooms = append(rooms, controlapi.Room{RoomId: r.ID, MatchId: &match, State: state, Players: &players, StartedAt: &started})
	}
	return rooms, nil
}

func (c *control) EndRoom(_ context.Context, req controlapi.EndRoomRequestObject) (controlapi.EndRoomResponseObject, error) {
	if err := c.withRoom(req.RoomId, func(*room) {}); err != nil {
		return controlapi.EndRoom404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	reason := "ended"
	if req.Body != nil && req.Body.Reason != nil {
		reason = *req.Body.Reason
	}
	c.end(reason)
	return controlapi.EndRoom202Response{}, nil
}

func (c *control) KickPlayer(_ context.Context, req controlapi.KickPlayerRequestObject) (controlapi.KickPlayerResponseObject, error) {
	err := c.withRoom(req.RoomId, func(r *room) {
		r.Players = slices.DeleteFunc(r.Players, func(p string) bool { return p == req.Body.PlayerId })
	})
	if err != nil {
		return controlapi.KickPlayer404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	return controlapi.KickPlayer204Response{}, nil
}

func (c *control) Broadcast(_ context.Context, req controlapi.BroadcastRequestObject) (controlapi.BroadcastResponseObject, error) {
	err := c.withRoom(req.RoomId, func(*room) { c.g.broadcasts = append(c.g.broadcasts, req.Body.Message) })
	if err != nil {
		return controlapi.Broadcast404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	return controlapi.Broadcast204Response{}, nil
}

func (c *control) PauseRoom(_ context.Context, req controlapi.PauseRoomRequestObject) (controlapi.PauseRoomResponseObject, error) {
	if err := c.withRoom(req.RoomId, func(r *room) { r.Paused = true }); err != nil {
		return controlapi.PauseRoom404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	return controlapi.PauseRoom204Response{}, nil
}

func (c *control) ResumeRoom(_ context.Context, req controlapi.ResumeRoomRequestObject) (controlapi.ResumeRoomResponseObject, error) {
	if err := c.withRoom(req.RoomId, func(r *room) { r.Paused = false }); err != nil {
		return controlapi.ResumeRoom404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	return controlapi.ResumeRoom204Response{}, nil
}

func (c *control) ReloadConfig(_ context.Context, req controlapi.ReloadConfigRequestObject) (controlapi.ReloadConfigResponseObject, error) {
	c.g.mu.Lock()
	c.g.configVer = req.Body.Version
	c.g.mu.Unlock()
	return controlapi.ReloadConfig200JSONResponse{Applied: true}, nil
}

func (c *control) SetLogLevel(_ context.Context, req controlapi.SetLogLevelRequestObject) (controlapi.SetLogLevelResponseObject, error) {
	c.g.mu.Lock()
	c.g.logLevel = req.Body.Level
	c.g.mu.Unlock()
	return controlapi.SetLogLevel204Response{}, nil
}

func (c *control) GetMetrics(context.Context, controlapi.GetMetricsRequestObject) (controlapi.GetMetricsResponseObject, error) {
	_, players, _ := c.g.Room()
	return controlapi.GetMetrics200TextResponse(fmt.Sprintf("# TYPE mockgame_players gauge\nmockgame_players %d\n", len(players))), nil
}

func (c *control) RunCommand(_ context.Context, req controlapi.RunCommandRequestObject) (controlapi.RunCommandResponseObject, error) {
	if req.Name != "echo" {
		return controlapi.RunCommand404JSONResponse(ctlError("no_command", "no command "+req.Name)), nil
	}
	var body any
	if req.Body != nil {
		body = *req.Body
	}
	return controlapi.RunCommand200JSONResponse{Result: body}, nil
}

// snapshot is a room's state as the mock game saves it.
type snapshot struct {
	MatchID string   `json:"matchId"`
	Seq     int64    `json:"seq"`
	Players []string `json:"players"`
	Paused  bool     `json:"paused"`
}

func (c *control) SnapshotRoom(_ context.Context, req controlapi.SnapshotRoomRequestObject) (controlapi.SnapshotRoomResponseObject, error) {
	if !c.serves("snapshot") {
		return controlapi.SnapshotRoomdefaultJSONResponse{Body: notServed("snapshot"), StatusCode: http.StatusNotImplemented}, nil
	}
	var snap snapshot
	err := c.withRoom(req.RoomId, func(r *room) {
		snap = snapshot{MatchID: r.Match.MatchId, Seq: r.Match.Seq, Players: slices.Clone(r.Players), Paused: r.Paused}
	})
	if err != nil {
		return controlapi.SnapshotRoom404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	if c.g.cfg.Misbehave.BadSnapshot && len(snap.Players) > 0 {
		snap.Players = snap.Players[1:]
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	return controlapi.SnapshotRoom200ApplicationoctetStreamResponse{Body: bytes.NewReader(b), ContentLength: int64(len(b))}, nil
}

func (c *control) RestoreRoom(_ context.Context, req controlapi.RestoreRoomRequestObject) (controlapi.RestoreRoomResponseObject, error) {
	if !c.serves("restore") {
		return controlapi.RestoreRoomdefaultJSONResponse{Body: notServed("restore"), StatusCode: http.StatusNotImplemented}, nil
	}
	var snap snapshot
	var match agentapi.MatchContext
	for {
		part, err := req.Body.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return controlapi.RestoreRoomdefaultJSONResponse{Body: ctlError("bad_request", err.Error()), StatusCode: http.StatusBadRequest}, nil
		}
		b, err := io.ReadAll(part)
		if err != nil {
			return nil, err
		}
		switch part.FormName() {
		case "state":
			err = json.Unmarshal(b, &snap)
		case "match":
			err = json.Unmarshal(b, &match)
		}
		if err != nil {
			return controlapi.RestoreRoomdefaultJSONResponse{Body: ctlError("bad_request", part.FormName()+": "+err.Error()), StatusCode: http.StatusBadRequest}, nil
		}
	}
	if snap.MatchID == "" || match.MatchId != snap.MatchID {
		return controlapi.RestoreRoomdefaultJSONResponse{Body: ctlError("bad_request", "state and match do not belong together"), StatusCode: http.StatusBadRequest}, nil
	}
	c.g.mu.Lock()
	c.g.room = &room{ID: "room-" + match.MatchId, Match: match, Players: snap.Players, Paused: snap.Paused, done: make(chan struct{})}
	id := c.g.room.ID
	c.g.mu.Unlock()
	return controlapi.RestoreRoom200JSONResponse{RoomId: id}, nil
}

func (c *control) ReplayRoom(_ context.Context, req controlapi.ReplayRoomRequestObject) (controlapi.ReplayRoomResponseObject, error) {
	if !c.serves("replay") {
		return controlapi.ReplayRoomdefaultJSONResponse{Body: notServed("replay"), StatusCode: http.StatusNotImplemented}, nil
	}
	if err := c.withRoom(req.RoomId, func(*room) {}); err != nil {
		return controlapi.ReplayRoom404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	b := []byte("mockgame replay of " + req.RoomId)
	return controlapi.ReplayRoom200ApplicationoctetStreamResponse{Body: bytes.NewReader(b), ContentLength: int64(len(b))}, nil
}

func (c *control) SpectateRoom(_ context.Context, req controlapi.SpectateRoomRequestObject) (controlapi.SpectateRoomResponseObject, error) {
	if !c.serves("spectate") {
		return controlapi.SpectateRoomdefaultJSONResponse{Body: notServed("spectate"), StatusCode: http.StatusNotImplemented}, nil
	}
	if err := c.withRoom(req.RoomId, func(*room) {}); err != nil {
		return controlapi.SpectateRoom404JSONResponse{NoRoomJSONResponse: controlapi.NoRoomJSONResponse(ctlError("no_room", err.Error()))}, nil
	}
	return controlapi.SpectateRoom200JSONResponse{Port: c.g.cfg.Ports[0], Token: "spectate:" + req.Body.ViewerId, DelayS: 0}, nil
}

func (c *control) GetProfile(_ context.Context, req controlapi.GetProfileRequestObject) (controlapi.GetProfileResponseObject, error) {
	if !c.serves("profile") {
		return controlapi.GetProfiledefaultJSONResponse{Body: notServed("profile"), StatusCode: http.StatusNotImplemented}, nil
	}
	b := []byte("mockgame " + req.Params.Kind + " profile")
	return controlapi.GetProfile200ApplicationoctetStreamResponse{Body: bytes.NewReader(b), ContentLength: int64(len(b))}, nil
}

func (c *control) ReloadTLS(context.Context, controlapi.ReloadTLSRequestObject) (controlapi.ReloadTLSResponseObject, error) {
	return controlapi.ReloadTLS204Response{}, nil
}
