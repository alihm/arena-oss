package contract

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// loadYAML reads a spec as plain JSON values.
func loadYAML(t *testing.T, path string) any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := yaml.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// compile compiles a schema; assertFormat makes `format` a check rather than an annotation.
func compile(t *testing.T, path string, assertFormat bool) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	if assertFormat {
		c.AssertFormat()
	}
	s, err := c.Compile(path)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return s
}

func parse(t *testing.T, doc string) any {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("%s: %v", doc, err)
	}
	return v
}

// TestSpecsAreOpenAPI31 validates both specs against the OpenAPI 3.1 meta-schema.
func TestSpecsAreOpenAPI31(t *testing.T) {
	// The meta-schema's formats are annotations: a server URL with variables is not a URI until they are filled in.
	meta := compile(t, "testdata/oas-3.1-schema-2022-10-07.json", false)
	for _, spec := range []string{"openapi/agent.yaml", "openapi/control.yaml"} {
		if err := meta.Validate(loadYAML(t, spec)); err != nil {
			t.Errorf("%s is not valid OpenAPI 3.1: %v", spec, err)
		}
	}
}

// TestSpecReferencesResolve checks that every $ref in both specs points at something that exists.
func TestSpecReferencesResolve(t *testing.T) {
	docs := map[string]any{}
	for _, f := range []string{"agent.yaml", "control.yaml"} {
		var v any
		raw, err := os.ReadFile(filepath.Join("openapi", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		docs[f] = v
	}
	for f, doc := range docs {
		walkRefs(doc, func(ref string) {
			file, ptr, _ := strings.Cut(ref, "#")
			target := f
			if file != "" {
				target = filepath.Base(file)
			}
			d, ok := docs[target]
			if !ok {
				t.Errorf("%s: $ref %q names an unknown file", f, ref)
				return
			}
			for _, key := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
				m, ok := d.(map[string]any)
				if !ok {
					d = nil
					break
				}
				d = m[key]
			}
			if d == nil {
				t.Errorf("%s: $ref %q does not resolve", f, ref)
			}
		})
	}
}

func walkRefs(v any, fn func(string)) {
	switch x := v.(type) {
	case map[string]any:
		if r, ok := x["$ref"].(string); ok {
			fn(r)
		}
		for _, c := range x {
			walkRefs(c, fn)
		}
	case []any:
		for _, c := range x {
			walkRefs(c, fn)
		}
	}
}

// TestSharedSchemasMatch checks that control.yaml's copies of agent.yaml's shared schemas are identical, so each
// spec can stand alone for linters and generators without drifting.
func TestSharedSchemasMatch(t *testing.T) {
	schemas := func(spec string) map[string]any {
		raw, err := os.ReadFile(spec)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Components struct {
				Schemas map[string]any `yaml:"schemas"`
			} `yaml:"components"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Components.Schemas
	}
	agent, control := schemas("openapi/agent.yaml"), schemas("openapi/control.yaml")
	for _, name := range []string{"Error", "ContractVersion", "Player", "MatchContext"} {
		a, _ := json.Marshal(agent[name])
		c, _ := json.Marshal(control[name])
		if agent[name] == nil || !bytes.Equal(a, c) {
			t.Errorf("control.yaml's %s differs from agent.yaml's", name)
		}
	}
}

// TestSpecsCoverArchitecture checks that every endpoint of FluxArena Architecture › Agent API and › Control API is
// in the specs, and nothing else.
func TestSpecsCoverArchitecture(t *testing.T) {
	want := map[string][]string{
		"openapi/agent.yaml": {
			"POST /hello", "POST /ready", "GET /allocation", "POST /heartbeat", "POST /players/joined",
			"POST /players/left", "POST /match/ended", "POST /logs", "GET /slot", "GET /config", "POST /events",
			"POST /capacity",
		},
		"openapi/control.yaml": {
			"GET /health", "POST /drain", "DELETE /drain", "POST /restart", "GET /rooms", "POST /rooms/{roomId}/end",
			"POST /rooms/{roomId}/kick", "POST /rooms/{roomId}/broadcast", "POST /rooms/{roomId}/pause",
			"POST /rooms/{roomId}/resume", "POST /config/reload", "PUT /log-level", "GET /metrics",
			"POST /commands/{name}", "GET /rooms/{roomId}/snapshot", "POST /rooms/restore",
			"GET /rooms/{roomId}/replay", "POST /rooms/{roomId}/spectate", "GET /debug/profile", "POST /tls/reload",
		},
	}
	for spec, ops := range want {
		raw, err := os.ReadFile(spec)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Paths map[string]map[string]any `yaml:"paths"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		var got []string
		for path, item := range doc.Paths {
			for method := range item {
				got = append(got, strings.ToUpper(method)+" "+path)
			}
		}
		slices.Sort(got)
		slices.Sort(ops)
		if !slices.Equal(got, ops) {
			t.Errorf("%s operations:\n got %v\nwant %v", spec, got, ops)
		}
	}
}

// TestSchemasAcceptArchitectureExamples validates Architecture's own examples against the published schemas.
func TestSchemasAcceptArchitectureExamples(t *testing.T) {
	for schema, example := range map[string]string{
		"schemas/match.schema.json":       "testdata/match.json",
		"schemas/hello.schema.json":       "testdata/hello.json",
		"schemas/hello-reply.schema.json": "testdata/hello-reply.json",
		"schemas/config.schema.json":      "testdata/config.json",
	} {
		raw, err := os.ReadFile(example)
		if err != nil {
			t.Fatal(err)
		}
		if err := compile(t, schema, true).Validate(parse(t, string(raw))); err != nil {
			t.Errorf("%s against %s: %v", example, schema, err)
		}
	}
}

// TestSchemasRejectBadDocuments checks that the schemas refuse what the contract forbids, while unknown fields pass
// (both sides ignore them, Architecture › Handshake › Versioning).
func TestSchemasRejectBadDocuments(t *testing.T) {
	const match = `{"contract": "1.0", "seq": 1, "slotId": "s", "matchId": "m", "matchToken": "t", "port": 23411,
		"containerPort": 7001, "players": [{"playerId": "p", "seat": "x"}], "allocatedAt": "2026-11-30T10:22:05Z",
		"maxDurationS": 2400%s}`
	cases := []struct {
		name, schema, doc string
		ok                bool
	}{
		{"match minimal", "match", strings.Replace(match, "%s", "", 1), true},
		{"match unknown field", "match", strings.Replace(match, "%s", `, "futureField": 1`, 1), true},
		{"match no matchId", "match", strings.Replace(strings.Replace(match, `"matchId": "m",`, "", 1), "%s", "", 1), false},
		{"match port too high", "match", strings.Replace(strings.Replace(match, "23411", "70000", 1), "%s", "", 1), false},
		{"match seq zero", "match", strings.Replace(strings.Replace(match, `"seq": 1`, `"seq": 0`, 1), "%s", "", 1), false},
		{"match bad time", "match", strings.Replace(strings.Replace(match, "2026-11-30T10:22:05Z", "yesterday", 1), "%s", "", 1), false},
		{"match player without seat", "match", strings.Replace(strings.Replace(match, `, "seat": "x"`, "", 1), "%s", "", 1), false},
		{"hello minimal", "hello", `{"contract": "1.0", "level": 1}`, true},
		{"hello level 4", "hello", `{"contract": "1.0", "level": 4}`, false},
		{"hello bad contract", "hello", `{"contract": "1", "level": 1}`, false},
		{"hello control port 0", "hello", `{"contract": "1.0", "level": 2, "controlPort": 0}`, false},
		{"hello bad command name", "hello", `{"contract": "1.0", "level": 2, "commands": [{"name": "Give Item", "schema": {}}]}`, false},
		{"hello unknown capability", "hello", `{"contract": "1.0", "level": 1, "capabilities": ["teleport"]}`, true},
		{"reply without heartbeat", "hello-reply", `{"slotId": "s", "contract": "1.0", "level": 1, "accepted": []}`, false},
		{"config secret not a string", "config", `{"version": "1", "settings": {}, "secrets": {"k": 1}}`, false},
		{"config without secrets", "config", `{"version": "1", "settings": {}}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := compile(t, "schemas/"+c.schema+".schema.json", true).Validate(parse(t, c.doc))
			if (err == nil) != c.ok {
				t.Errorf("valid = %v, want %v (%v)", err == nil, c.ok, err)
			}
		})
	}
}
