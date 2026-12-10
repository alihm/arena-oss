package conformance

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/runonflux/arena-oss/contract/agentapi"
	"github.com/runonflux/arena-oss/contract/controlapi"
)

// Endpoint is a control API operation and the capability that requires it.
type Endpoint struct {
	Capability string // a capability, or "level 2" for what every level 2 game serves
	Method     string
	Path       string // under /v1, with its parameters filled in
	Answers404 bool   // the spec gives it a 404 answer (no such room or command), so a 404 is not a missing route
}

// levelTwo is the x-capability of the operations every level 2 game serves (health).
const levelTwo = "level 2"

// pathValue fills a control API path parameter: any value will do for a call that must be refused.
const pathValue = "conformance"

// ControlEndpoints lists the control API operations a game must serve: each operation whose x-capability (in the
// contract's control.yaml) is a declared capability, and with level 2 or more the level 2 ones. Sorted by path.
func ControlEndpoints(level int, caps []string) ([]Endpoint, error) {
	spec, err := controlapi.GetSpec()
	if err != nil {
		return nil, err
	}
	var out []Endpoint
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			c, err := capabilityOf(op)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, path, err)
			}
			if (c == levelTwo && level >= 2) || slices.Contains(caps, c) {
				out = append(out, Endpoint{Capability: c, Method: method, Path: fillParams(path),
					Answers404: op.Responses.Value("404") != nil})
			}
		}
	}
	slices.SortFunc(out, func(a, b Endpoint) int { return strings.Compare(a.Path+" "+a.Method, b.Path+" "+b.Method) })
	return out, nil
}

func capabilityOf(op *openapi3.Operation) (string, error) {
	switch v := op.Extensions["x-capability"].(type) {
	case string:
		return v, nil
	case json.RawMessage:
		var s string
		err := json.Unmarshal(v, &s)
		return s, err
	}
	return "", errors.New("no x-capability")
}

func fillParams(path string) string {
	var b strings.Builder
	for {
		open := strings.IndexByte(path, '{')
		if open < 0 {
			b.WriteString(path)
			return b.String()
		}
		end := strings.IndexByte(path[open:], '}')
		if end < 0 {
			b.WriteString(path)
			return b.String()
		}
		b.WriteString(path[:open] + pathValue)
		path = path[open+end+1:]
	}
}

// validate checks the JSON document doc against a schema of the agent API ("agent") or the control API ("control").
func validate(api, schema string, doc []byte) error {
	var spec *openapi3.T
	var err error
	if api == "agent" {
		spec, err = agentapi.GetSpec()
	} else {
		spec, err = controlapi.GetSpec()
	}
	if err != nil {
		return err
	}
	ref, ok := spec.Components.Schemas[schema]
	if !ok || ref.Value == nil {
		return fmt.Errorf("no schema %s in the %s API", schema, api)
	}
	var v any
	if err := json.Unmarshal(doc, &v); err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	if err := ref.Value.VisitJSON(v); err != nil {
		var se *openapi3.SchemaError
		if errors.As(err, &se) {
			return fmt.Errorf("/%s: %s", strings.Join(se.JSONPointer(), "/"), se.Reason)
		}
		return err
	}
	return nil
}
