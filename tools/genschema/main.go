// Command genschema writes the contract's published JSON Schemas (contract/schemas/) from the agent API spec, so the
// spec stays the one source (arena plan P1.2 T01). Each schema is a component of contract/openapi/agent.yaml, with
// the components it refers to copied into $defs and its references rewritten to them. Key order follows the spec.
//
//	go run ./tools/genschema          write the schemas
//	go run ./tools/genschema -check   fail if a written schema differs
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	spec    = "contract/openapi/agent.yaml"
	outDir  = "contract/schemas"
	refBase = "#/components/schemas/"
	dialect = "https://json-schema.org/draft/2020-12/schema"
)

// published names each published schema's file, component and title.
var published = []struct{ file, component, title string }{
	{"match.schema.json", "MatchContext", "Arena Contract 1.0: match.json"},
	{"hello.schema.json", "Hello", "Arena Contract 1.0: hello"},
	{"hello-reply.schema.json", "HelloReply", "Arena Contract 1.0: hello reply"},
	{"config.schema.json", "GameConfig", "Arena Contract 1.0: config.json"},
}

func main() {
	check := flag.Bool("check", false, "fail if a schema on disk differs from the generated one")
	flag.Parse()
	if err := run(*check); err != nil {
		fmt.Fprintln(os.Stderr, "genschema:", err)
		os.Exit(1)
	}
}

func run(check bool) error {
	raw, err := os.ReadFile(spec)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("%s: %w", spec, err)
	}
	schemas := lookup(doc.Content[0], "components", "schemas")
	if schemas == nil {
		return fmt.Errorf("%s: no components.schemas", spec)
	}
	var stale []string
	for _, p := range published {
		out, err := build(schemas, p.component, p.title)
		if err != nil {
			return err
		}
		path := filepath.Join(outDir, p.file)
		if check {
			cur, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(cur, out) {
				stale = append(stale, path)
			}
			continue
		}
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, out, 0o644); err != nil {
			return err
		}
	}
	if len(stale) > 0 {
		return fmt.Errorf("out of date, run make gen: %s", strings.Join(stale, ", "))
	}
	return nil
}

// build returns the schema for component name: the component itself, with every component it refers to, directly
// or not, in $defs.
func build(schemas *yaml.Node, name, title string) ([]byte, error) {
	root := lookup(schemas, name)
	if root == nil {
		return nil, fmt.Errorf("no component %q", name)
	}
	var deps []string
	if err := collect(schemas, root, &deps, map[string]bool{name: true}); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString("{\n")
	fmt.Fprintf(&b, "  %q: %q,\n  %q: %q,\n", "$schema", dialect, "title", title)
	if err := members(&b, root, 1); err != nil {
		return nil, err
	}
	if len(deps) > 0 {
		b.WriteString(",\n  \"$defs\": {")
		for i, d := range deps {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "\n    %q: ", d)
			if err := encode(&b, lookup(schemas, d), 2); err != nil {
				return nil, err
			}
		}
		b.WriteString("\n  }")
	}
	b.WriteString("\n}\n")
	if !json.Valid(b.Bytes()) {
		return nil, fmt.Errorf("%s: generated invalid JSON", name)
	}
	return b.Bytes(), nil
}

// collect appends to deps, in first-use order, every component n refers to, directly or not.
func collect(schemas, n *yaml.Node, deps *[]string, seen map[string]bool) error {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Value != "$ref" {
				continue
			}
			d, ok := strings.CutPrefix(v.Value, refBase)
			if !ok {
				return fmt.Errorf("reference %q is not to a component of %s", v.Value, spec)
			}
			if seen[d] {
				continue
			}
			seen[d] = true
			*deps = append(*deps, d)
			target := lookup(schemas, d)
			if target == nil {
				return fmt.Errorf("reference to missing component %q", d)
			}
			if err := collect(schemas, target, deps, seen); err != nil {
				return err
			}
		}
	}
	for _, c := range n.Content {
		if err := collect(schemas, c, deps, seen); err != nil {
			return err
		}
	}
	return nil
}

// lookup follows mapping keys from n.
func lookup(n *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == k {
				next = n.Content[i+1]
			}
		}
		n = next
	}
	return n
}

// encode writes n as indented JSON, in the spec's key order, with component references pointing into $defs.
func encode(b *bytes.Buffer, n *yaml.Node, depth int) error {
	switch n.Kind {
	case yaml.MappingNode:
		if len(n.Content) == 0 {
			b.WriteString("{}")
			return nil
		}
		b.WriteString("{\n")
		if err := members(b, n, depth+1); err != nil {
			return err
		}
		b.WriteString("\n" + indent(depth) + "}")
	case yaml.SequenceNode:
		b.WriteByte('[')
		for i, c := range n.Content {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := encode(b, c, depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case yaml.ScalarNode:
		return scalar(b, n)
	default:
		return fmt.Errorf("line %d: unsupported YAML node", n.Line)
	}
	return nil
}

// members writes the key-value pairs of mapping n at depth, without braces.
func members(b *bytes.Buffer, n *yaml.Node, depth int) error {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if i > 0 {
			b.WriteString(",\n")
		}
		k, v := n.Content[i], n.Content[i+1]
		key, _ := json.Marshal(k.Value)
		fmt.Fprintf(b, "%s%s: ", indent(depth), key)
		if k.Value == "$ref" {
			ref, _ := json.Marshal("#/$defs/" + strings.TrimPrefix(v.Value, refBase))
			b.Write(ref)
			continue
		}
		if err := encode(b, v, depth); err != nil {
			return err
		}
	}
	return nil
}

func scalar(b *bytes.Buffer, n *yaml.Node) error {
	var v any
	if err := n.Decode(&v); err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	if n.Tag == "!!str" {
		v = n.Value
	}
	out, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	b.Write(out)
	return nil
}

func indent(depth int) string { return strings.Repeat("  ", depth) }
