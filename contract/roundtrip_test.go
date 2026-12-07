package contract_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// stubAgent serves the agent API with the generated strict server. Only the calls the test makes are implemented;
// the embedded interface panics on the rest.
type stubAgent struct {
	agentapi.StrictServerInterface
	match *agentapi.MatchContext
}

func (s *stubAgent) Hello(_ context.Context, req agentapi.HelloRequestObject) (agentapi.HelloResponseObject, error) {
	if req.Body.Contract != "1.0" {
		return agentapi.Hello409JSONResponse{Error: struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}{Code: "unsupported_contract", Message: "only 1.x is supported"}}, nil
	}
	return agentapi.Hello200JSONResponse{SlotId: "slot1", Contract: "1.0", Level: req.Body.Level, Accepted: []string{}, HeartbeatMs: 5000}, nil
}

func (s *stubAgent) GetAllocation(context.Context, agentapi.GetAllocationRequestObject) (agentapi.GetAllocationResponseObject, error) {
	if s.match == nil {
		return agentapi.GetAllocation204Response{}, nil
	}
	return agentapi.GetAllocation200JSONResponse(*s.match), nil
}

// TestGoClientServerRoundTrip runs the generated Go client against the generated Go server, mounted under /v1 as the
// agent serves it, with Architecture's match.json example as the allocation.
func TestGoClientServerRoundTrip(t *testing.T) {
	raw, err := os.ReadFile("testdata/match.json")
	if err != nil {
		t.Fatal(err)
	}
	var match agentapi.MatchContext
	if err := json.Unmarshal(raw, &match); err != nil {
		t.Fatal(err)
	}
	agent := &stubAgent{}
	mux := http.NewServeMux()
	srv := httptest.NewServer(agentapi.HandlerFromMuxWithBaseURL(agentapi.NewStrictHandler(agent, nil), mux, "/v1"))
	defer srv.Close()
	c, err := agentapi.NewClientWithResponses(srv.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	hello, err := c.HelloWithResponse(ctx, agentapi.Hello{Contract: "1.0", Level: 1})
	if err != nil || hello.JSON200 == nil || hello.JSON200.HeartbeatMs != 5000 || hello.JSON200.Level != 1 {
		t.Fatalf("hello: %v %+v", err, hello)
	}
	old, err := c.HelloWithResponse(ctx, agentapi.Hello{Contract: "2.0", Level: 1})
	if err != nil || old.StatusCode() != http.StatusConflict {
		t.Fatalf("hello with an unsupported major: %v %d", err, old.StatusCode())
	}

	wait := 30
	none, err := c.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
	if err != nil || none.StatusCode() != http.StatusNoContent || none.JSON200 != nil {
		t.Fatalf("allocation before one exists: %v %d", err, none.StatusCode())
	}
	agent.match = &match
	got, err := c.GetAllocationWithResponse(ctx, &agentapi.GetAllocationParams{Wait: &wait})
	if err != nil || got.JSON200 == nil {
		t.Fatalf("allocation: %v %+v", err, got)
	}
	if got.JSON200.MatchId != "m_01JD8Z6Q4K" || got.JSON200.Port != 23411 || got.JSON200.ContainerPort != 7001 ||
		len(got.JSON200.Players) != 1 || got.JSON200.Players[0].Seat != "<seat token>" || (*got.JSON200.Config)["rounds"] != 5.0 {
		t.Errorf("allocation did not round-trip: %+v", got.JSON200)
	}
}
