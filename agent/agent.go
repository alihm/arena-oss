// Package agent is the FluxArena agent, which runs beside every game server in its own container (Architecture ›
// The agent). This first part (arena plan P1.2 T03) links the slot to the platform:
//
//   - its identity: an nkey the agent makes once and keeps in its own volume (/agent), never seen by the game;
//   - bootstrap: the first connection to the agents' NATS shows the slot's bootstrap token and that key, and arena's
//     agentgw admits it only from the node FluxOS runs the slot on; later connections, after a restart or when the
//     24-hour credentials run out, show the key alone (arena plan P1.2 D19);
//   - announce: the slot's ports, every 5 s on slot.<id>.announce;
//   - the join-token keys (JWKS), asked for on slot.<id>.jwks and kept (arena plan P1.2 D3, D7).
//
// Its second part (T04) is the game side, in gameapi: the agent API on :7070, matches from slot.<id>.allocate,
// control commands from slot.<id>.control, the slot config from slot.<id>.config, and match events on
// slot.<id>.match (arena plan P1.2 D20–D23).
//
// The subjects are arena's (api/nats/subjects.yaml); the payloads are in natsapi.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/beacon"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
)

// The agent's subjects (arena's api/nats/subjects.yaml). Its credentials allow slot.<id>.> and node.metric.<node>.
const (
	announceSubject = "slot.%s.announce"
	jwksSubject     = "slot.%s.jwks"
	inboxPrefix     = "slot.%s.inbox"
)

// Agent is a running agent.
type Agent struct {
	cfg         Config
	key         *identity
	slot        *gameapi.Slot
	changed     chan struct{} // announce now
	reconfigure chan struct{} // ask for the slot config again
	// secretsVersion is the version of the secrets written to .arena/ (arena plan P1.3 D14); only configure uses it.
	secretsVersion string
	base           *slog.Logger // cfg.Log before the tee (extras.go)
	tun            tunables     // the agent's settings in force; mu guards it
	stop           context.CancelCauseFunc
	beacon         *beacon.Beacon

	mu      sync.Mutex
	nc      *nats.Conn
	keys    map[string]json.RawMessage // join-token keys by kid
	fetched time.Time                  // when keys were last asked for
	viaKey  bool                       // the last connection was admitted on the key alone
}

// New checks cfg and loads or makes the agent's identity in cfg.StateDir.
func New(cfg Config) (*Agent, error) {
	cfg.defaults()
	if err := cfg.check(); err != nil {
		return nil, err
	}
	key, err := loadIdentity(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	a := &Agent{cfg: cfg, key: key, keys: map[string]json.RawMessage{}, changed: make(chan struct{}, 1),
		reconfigure: make(chan struct{}, 1), base: cfg.Log, tun: cfg.tunables()}
	a.cfg.Log = slog.New(&tee{next: cfg.Log.Handler(), a: a})
	if a.slot, err = a.newSlot(); err != nil {
		return nil, err
	}
	return a, nil
}

// PublicKey is the agent's identity as agentgw records it.
func (a *Agent) PublicKey() string { return a.key.public }

// Run serves the game and the beacon, connects, announces, keeps the join-token keys and the slot config, takes
// matches and control commands, and sends the slot's logs and the node's CPU steal until ctx ends, or until it
// accepts debug.exit. The game is served from the start: it may say hello before the agent reaches NATS.
func (a *Agent) Run(ctx context.Context) error {
	defer func() { _ = a.slot.Close() }()
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancelCause(ctx) // stops the server and goroutines below whichever way Run returns
	defer cancel(nil)
	a.mu.Lock()
	a.stop = cancel
	a.mu.Unlock()
	if err := a.serveAPI(ctx); err != nil {
		return err
	}
	if err := a.serveBeacon(ctx); err != nil {
		return err
	}
	wg.Go(func() { _ = a.slot.Run(ctx) })
	nc, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer nc.Close()
	a.mu.Lock()
	a.nc = nc
	a.mu.Unlock()
	a.cfg.Log.Info("agent connected", "slot", a.cfg.SlotID, "server", nc.ConnectedUrlRedacted(), "key", a.key.public)
	if err := a.subscribe(nc); err != nil {
		return err
	}
	wg.Go(func() { a.announce(ctx, nc) })
	wg.Go(func() { a.refreshKeys(ctx, nc) })
	wg.Go(func() { a.configure(ctx, nc) })
	wg.Go(func() { a.reportSteal(ctx, nc) })
	<-ctx.Done()
	if errors.Is(context.Cause(ctx), errDebugExit) {
		a.base.Info("agent stopped by debug.exit")
	}
	return nil
}

// connect opens the agent's NATS connection. A key kept from an earlier start is shown alone first; when agentgw does
// not know it (a new node, or its record is gone), the bootstrap token goes with it. A new key always goes with the
// token. It tries until ctx ends.
func (a *Agent) connect(ctx context.Context) (*nats.Conn, error) {
	withToken := a.key.created
	for {
		nc, err := a.dial(withToken)
		if err == nil {
			a.mu.Lock()
			a.viaKey = !withToken
			a.mu.Unlock()
			return nc, nil
		}
		refused := errors.Is(err, nats.ErrAuthorization) || errors.Is(err, nats.ErrAuthExpired)
		if refused && !withToken && a.cfg.BootstrapToken != "" {
			a.cfg.Log.Info("the kept key was refused; bootstrapping with the token", "err", err)
			withToken = true
			continue
		}
		a.cfg.Log.Warn("NATS not reached", "err", err, "withToken", withToken)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(a.cfg.RetryWait):
		}
	}
}

func (a *Agent) dial(withToken bool) (*nats.Conn, error) {
	opts := []nats.Option{
		nats.Name(a.cfg.SlotID),
		nats.Nkey(a.key.public, a.key.sign),
		nats.CustomInboxPrefix(fmt.Sprintf(inboxPrefix, a.cfg.SlotID)),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(a.cfg.RetryWait),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				a.cfg.Log.Info("NATS disconnected", "err", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) { a.cfg.Log.Info("NATS reconnected", "server", nc.ConnectedUrlRedacted()) }),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) { a.cfg.Log.Warn("NATS", "err", err) }),
	}
	if withToken {
		opts = append(opts, nats.Token(a.cfg.BootstrapToken))
	}
	switch {
	case a.cfg.CAPin != nil:
		opts = append(opts, (&pinned{pin: a.cfg.CAPin, next: a.cfg.Dialer}).options()...)
	case a.cfg.Dialer != nil:
		opts = append(opts, nats.SetCustomDialer(a.cfg.Dialer))
	}
	var servers string
	for i, u := range a.cfg.NATSURLs {
		if i > 0 {
			servers += ","
		}
		servers += u
	}
	return nats.Connect(servers, opts...)
}

// AdmittedOnKey reports whether the current connection was admitted on the kept key alone, without the token.
func (a *Agent) AdmittedOnKey() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.viaKey
}

// announce publishes the slot's announce now and every AnnounceEvery.
func (a *Agent) announce(ctx context.Context, nc *nats.Conn) {
	subject := fmt.Sprintf(announceSubject, a.cfg.SlotID)
	every := a.settings().announce
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if now := a.settings().announce; now != every { // a new setting
			every = now
			t.Reset(every)
		}
		b, err := proto.Marshal(a.announcement())
		if err == nil {
			err = nc.Publish(subject, b)
		}
		if err != nil {
			a.cfg.Log.Warn("announce", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.changed: // the game's state changed: announce it now
		}
	}
}

func (a *Agent) announcement() *natsapi.Announce {
	m := &natsapi.Announce{SlotId: a.cfg.SlotID, AgentVersion: a.cfg.Version, NodeIp: a.cfg.NodeIP,
		Game: a.slot.State(), SentAt: timestamppb.Now()}
	for i, public := range a.cfg.PublicPorts {
		m.Ports = append(m.Ports, &natsapi.Port{PublicPort: uint32(public), ContainerPort: uint32(a.cfg.GamePorts[i])}) //nolint:gosec // ports are checked to be 1-65535
	}
	for _, p := range a.slot.FreePorts() {
		m.FreePorts = append(m.FreePorts, uint32(p)) //nolint:gosec // as above
	}
	return m
}

// jwks is an RFC 7517 JWK Set; only each key's kid is read here.
type jwks struct {
	Keys []json.RawMessage `json:"keys"`
}

// refreshKeys asks for the join-token keys now and every JWKSRefresh; until it has them, every RetryWait.
func (a *Agent) refreshKeys(ctx context.Context, nc *nats.Conn) {
	for {
		wait := a.settings().jwksRefresh
		if err := a.fetchKeys(ctx, nc); err != nil {
			a.cfg.Log.Warn("join-token keys", "err", err)
			wait = a.cfg.RetryWait
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (a *Agent) fetchKeys(ctx context.Context, nc *nats.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	a.mu.Lock()
	a.fetched = time.Now()
	a.mu.Unlock()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(jwksSubject, a.cfg.SlotID), nil)
	if err != nil {
		return err
	}
	var set jwks
	if err := json.Unmarshal(msg.Data, &set); err != nil {
		return fmt.Errorf("the JWK Set: %w", err)
	}
	keys := map[string]json.RawMessage{}
	for _, k := range set.Keys {
		var id struct {
			Kid string `json:"kid"`
		}
		if json.Unmarshal(k, &id) == nil && id.Kid != "" {
			keys[id.Kid] = k
		}
	}
	a.mu.Lock()
	a.keys = keys
	a.mu.Unlock()
	return nil
}

// Key returns the join-token key named kid. A kid it does not have makes it ask again, at most once per RetryWait,
// so a key allocator has just added is found (arena plan P1.2 D7).
func (a *Agent) Key(ctx context.Context, kid string) (json.RawMessage, bool) {
	a.mu.Lock()
	k, ok := a.keys[kid]
	nc, stale := a.nc, time.Since(a.fetched) >= a.cfg.RetryWait
	a.mu.Unlock()
	if ok || nc == nil || !stale {
		return k, ok
	}
	if err := a.fetchKeys(ctx, nc); err != nil {
		a.cfg.Log.Warn("join-token keys", "err", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	k, ok = a.keys[kid]
	return k, ok
}
