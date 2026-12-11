package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/jointoken"
	"github.com/runonflux/arena-oss/agent/natsapi"
	"github.com/runonflux/arena-oss/contract/testkit/mockgame"
)

// TestMatchOverNATS (plan P1.2 T04, D21, D23): the agent takes its config from slot.<id>.config, announces the
// game Ready, accepts a match on slot.<id>.allocate, reports it confirmed and ended on slot.<id>.match, and obeys a
// drain on slot.<id>.control, refusing the next match.
func TestMatchOverNATS(t *testing.T) {
	url := natsServer(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk, _ := jointoken.PublicJWK(&key.PublicKey, "k1")
	set, _ := json.Marshal(map[string]any{"keys": []any{jwk}})
	respond := func(subject string, reply func(*nats.Msg) []byte) {
		if _, err := nc.Subscribe(subject, func(m *nats.Msg) { _ = m.Respond(reply(m)) }); err != nil {
			t.Fatal(err)
		}
	}
	respond("slot.s1.jwks", func(*nats.Msg) []byte { return set })
	respond("slot.s1.config", func(m *nats.Msg) []byte {
		b, _ := proto.Marshal(&natsapi.SlotConfig{Version: "v1", Recycle: natsapi.SlotConfig_RECYCLE_RESET,
			GameUid: uint32(os.Getuid()), GameGid: uint32(os.Getgid())}) //nolint:gosec // uid and gid
		return b
	})
	events, _ := nc.SubscribeSync("slot.s1.match")
	announces, _ := nc.SubscribeSync("slot.s1.announce")
	_ = nc.Flush()

	cfg := testConfig(t, url)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.APIListener = l
	cfg.Game.HeartbeatEvery = 100 * time.Millisecond
	run(t, cfg)
	game, err := mockgame.New(mockgame.Config{Level: 1, Ports: []int{cfg.GamePorts[0]}, Host: "127.0.0.1", DataDir: cfg.GameDir,
		AgentURL: "http://" + l.Addr().String(), MatchDuration: 300 * time.Millisecond, AllocationWait: 1,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _ = game.Run(ctx) }()

	ready := func(want bool) *natsapi.Announce {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			m, err := announces.NextMsg(time.Second)
			if err != nil {
				continue
			}
			var a natsapi.Announce
			if proto.Unmarshal(m.Data, &a) == nil && a.GetGame().GetReady() == want && a.GetGame().GetConfigVersion() == "v1" {
				return &a
			}
		}
		t.Fatalf("no announce with ready %v", want)
		return nil
	}
	ready(true)
	allocate := func(id string) *natsapi.AllocateReply {
		t.Helper()
		seat, _ := jointoken.Sign(key, "k1", jointoken.Claims{Issuer: jointoken.Issuer, Slot: "s1", Player: "p1", Match: id,
			Expires: time.Now().Add(time.Hour).Unix()})
		b, _ := proto.Marshal(&natsapi.AllocateRequest{Match: &natsapi.Match{MatchId: id, Port: 23411, ContainerPort: 7001,
			MaxDurationS: 30, AllocatedAt: timestamppb.Now(), Players: []*natsapi.Player{{PlayerId: "p1", Seat: seat}}}})
		m, err := nc.Request("slot.s1.allocate", b, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var rep natsapi.AllocateReply
		if err := proto.Unmarshal(m.Data, &rep); err != nil {
			t.Fatal(err)
		}
		return &rep
	}
	if rep := allocate("m1"); !rep.GetAccepted() {
		t.Fatalf("m1 refused: %s", rep.GetReason())
	}
	for _, want := range []string{"confirmed", "ended"} {
		m, err := events.NextMsg(10 * time.Second)
		if err != nil {
			t.Fatalf("no %s event: %v", want, err)
		}
		var e natsapi.MatchEvent
		if err := proto.Unmarshal(m.Data, &e); err != nil || e.GetMatchId() != "m1" || e.GetSlotId() != "s1" {
			t.Fatalf("event %v (%v)", &e, err)
		}
		if got := map[bool]string{e.GetConfirmed() != nil: "confirmed", e.GetEnded() != nil: "ended"}[true]; got != want {
			t.Fatalf("event %v, want %s", &e, want)
		}
	}
	b, _ := proto.Marshal(&natsapi.Control{Command: &natsapi.Control_Inspect_{Inspect: &natsapi.Control_Inspect{}}})
	m, err := nc.Request("slot.s1.control", b, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var ir natsapi.ControlReply
	if err := proto.Unmarshal(m.Data, &ir); err != nil || ir.GetError() != "" || len(ir.GetMatchJson()) != 0 {
		t.Fatalf("inspect after the match: %q %q %v", ir.GetMatchJson(), ir.GetError(), err)
	}
	b, _ = proto.Marshal(&natsapi.Control{Command: &natsapi.Control_Drain{Drain: true}})
	m, err = nc.Request("slot.s1.control", b, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var cr natsapi.ControlReply
	if err := proto.Unmarshal(m.Data, &cr); err != nil || cr.GetError() != "" {
		t.Fatalf("drain: %v %v", cr.GetError(), err)
	}
	if a := ready(false); !a.GetGame().GetDraining() {
		t.Errorf("announce %v, want draining", a.GetGame())
	}
	if rep := allocate("m2"); rep.GetAccepted() || rep.GetReason() != "draining" {
		t.Errorf("m2 while draining: %v", rep)
	}
}
