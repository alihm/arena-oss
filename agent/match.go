package agent

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The subjects of the agent's game side (arena's api/nats/subjects.yaml; arena plan P1.2 D21, D23).
const (
	allocateSubject = "slot.%s.allocate"
	controlSubject  = "slot.%s.control"
	configSubject   = "slot.%s.config"
	secretsSubject  = "slot.%s.secrets"
	matchSubject    = "slot.%s.match"
)

// newSlot makes the game side of the agent.
func (a *Agent) newSlot() (*gameapi.Slot, error) {
	gc := a.cfg.Game
	gc.SlotID, gc.DataDir, gc.GameHost, gc.Log = a.cfg.SlotID, a.cfg.GameDir, a.cfg.GameHost, a.cfg.Log
	for i, p := range a.cfg.PublicPorts {
		gc.Ports = append(gc.Ports, gameapi.Port{Public: p, Container: a.cfg.GamePorts[i]})
	}
	gc.Keys, gc.Events, gc.Changed, gc.Logs = a.Key, a.publishEvent, a.poke, a.publishLogs
	return gameapi.New(gc)
}

// Slot is the agent's game side.
func (a *Agent) Slot() *gameapi.Slot { return a.slot }

// poke makes the agent announce now: what it announces changed.
func (a *Agent) poke() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

// serveAPI serves the agent API to the game until ctx ends.
func (a *Agent) serveAPI(ctx context.Context) error {
	l := a.cfg.APIListener
	if l == nil {
		var err error
		if l, err = net.Listen("tcp", a.cfg.APIAddr); err != nil {
			return fmt.Errorf("agent API: %w", err)
		}
	}
	h := a.slot.Handler()
	if a.cfg.WrapAPI != nil {
		h = a.cfg.WrapAPI(h)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: a.cfg.RequestTimeout}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.cfg.Log.Error("agent API", "err", err)
		}
	}()
	return nil
}

// publishEvent sends a match event on slot.<id>.match.
func (a *Agent) publishEvent(e *natsapi.MatchEvent) {
	a.mu.Lock()
	nc := a.nc
	a.mu.Unlock()
	b, err := proto.Marshal(e)
	if err == nil && nc != nil {
		err = nc.Publish(fmt.Sprintf(matchSubject, a.cfg.SlotID), b)
	}
	if err != nil || nc == nil {
		a.cfg.Log.Error("a match event was not sent", "match", e.GetMatchId(), "err", err)
	}
}

// subscribe takes allocations and control commands on the slot's subjects.
func (a *Agent) subscribe(nc *nats.Conn) error {
	if _, err := nc.Subscribe(fmt.Sprintf(allocateSubject, a.cfg.SlotID), a.allocate); err != nil {
		return err
	}
	_, err := nc.Subscribe(fmt.Sprintf(controlSubject, a.cfg.SlotID), a.control)
	return err
}

// allocate answers an AllocateRequest at once: accepted, or refused with the reason.
func (a *Agent) allocate(msg *nats.Msg) {
	var req natsapi.AllocateRequest
	rep := &natsapi.AllocateReply{}
	if err := proto.Unmarshal(msg.Data, &req); err != nil || req.GetMatch() == nil {
		rep.Reason = gameapi.BadRequest
	} else if _, reason := a.slot.Allocate(req.GetMatch()); reason != "" {
		rep.Reason = reason
	} else {
		rep.Accepted = true
	}
	a.cfg.Log.Info("allocation", "match", req.GetMatch().GetMatchId(), "accepted", rep.Accepted, "reason", rep.Reason)
	a.respond(msg, rep)
}

// control applies a control command.
func (a *Agent) control(msg *nats.Msg) {
	var c natsapi.Control
	rep := &natsapi.ControlReply{}
	var err error
	if err = proto.Unmarshal(msg.Data, &c); err == nil {
		switch cmd := c.Command.(type) {
		case *natsapi.Control_Drain:
			err = a.slot.SetDrain(cmd.Drain)
		case *natsapi.Control_Restart_:
			err = a.slot.RequestRestart(cmd.Restart.GetNow())
		case *natsapi.Control_ConfigChanged_:
			select {
			case a.reconfigure <- struct{}{}:
			default:
			}
		case *natsapi.Control_DebugExit_:
			err = a.debugExit()
		case *natsapi.Control_Inspect_:
			rep.MatchJson, err = a.slot.MatchJSON()
		default:
			err = errors.New("unknown control command")
		}
	}
	if err != nil {
		rep.Error = err.Error()
	}
	a.cfg.Log.Info("control", "command", fmt.Sprintf("%T", c.Command), "err", err)
	a.respond(msg, rep)
}

func (a *Agent) respond(msg *nats.Msg, m proto.Message) {
	b, err := proto.Marshal(m)
	if err == nil {
		err = msg.Respond(b)
	}
	if err != nil {
		a.cfg.Log.Warn("NATS reply", "subject", msg.Subject, "err", err)
	}
}

// configure asks fleet for the slot config at start and after each config_changed, retrying every RetryWait until
// it has one: the slot takes no match before.
func (a *Agent) configure(ctx context.Context, nc *nats.Conn) {
	version := ""
	for {
		sc, err := a.fetchConfig(ctx, nc, version)
		if err == nil {
			err = a.slot.Apply(sc)
		}
		if err == nil {
			a.applySettings(sc.GetSettings())
			err = a.syncSecrets(ctx, nc, sc.GetSecretsVersion())
		}
		wait := a.cfg.RetryWait
		if err != nil {
			a.cfg.Log.Warn("slot config", "err", err)
		} else {
			version = sc.GetVersion()
			a.cfg.Log.Info("slot config applied", "version", version, "recycle", sc.GetRecycle().String())
			wait = -1
		}
		var retry <-chan time.Time
		if wait > 0 {
			retry = time.After(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-a.reconfigure:
		}
	}
}

// syncSecrets fetches the slot's secrets from slot.<id>.secrets when the config names a version the agent does not
// hold, and writes them to .arena/ (arena plan P1.3 D14): the slot secret as 64 hex characters (P1.2 D9), the
// certificate and key, and the next pair while fleet's rotation has one. Only configure calls it.
func (a *Agent) syncSecrets(ctx context.Context, nc *nats.Conn, version string) error {
	if version == "" || version == a.secretsVersion {
		return nil
	}
	b, err := proto.Marshal(&natsapi.SlotSecretsRequest{Version: a.secretsVersion})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(secretsSubject, a.cfg.SlotID), b)
	if err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	var s natsapi.SlotSecrets
	if err := proto.Unmarshal(msg.Data, &s); err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	if len(s.GetSlotSecret()) == 0 || s.GetCertPem() == "" || s.GetKeyPem() == "" {
		return errors.New("slot secrets: fleet sent an incomplete bundle")
	}
	if err := a.slot.WriteSecrets(hex.EncodeToString(s.GetSlotSecret()), []byte(s.GetCertPem()), []byte(s.GetKeyPem())); err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	if err := a.slot.WriteNextTLS([]byte(s.GetNextCertPem()), []byte(s.GetNextKeyPem())); err != nil {
		return fmt.Errorf("slot secrets: %w", err)
	}
	a.secretsVersion = s.GetVersion()
	a.cfg.Log.Info("slot secrets written", "version", s.GetVersion(), "cert", s.GetCertSha256(), "next", s.GetNextCertSha256())
	return nil
}

func (a *Agent) fetchConfig(ctx context.Context, nc *nats.Conn, version string) (*natsapi.SlotConfig, error) {
	b, err := proto.Marshal(&natsapi.SlotConfigRequest{Version: version})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(configSubject, a.cfg.SlotID), b)
	if err != nil {
		return nil, err
	}
	var sc natsapi.SlotConfig
	if err := proto.Unmarshal(msg.Data, &sc); err != nil {
		return nil, err
	}
	return &sc, nil
}
