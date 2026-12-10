package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	var stderr bytes.Buffer
	o, asJSON, err := parse([]string{"--image", "g:1", "--agent-image", "a:1", "--ports", "7001, 7002",
		"--env", "A=1", "--env", "B=x=y", "--json"}, &stderr)
	if err != nil || o.Image != "g:1" || o.AgentImage != "a:1" || !slices.Equal(o.Ports, []int{7001, 7002}) ||
		!slices.Equal(o.Env, []string{"A=1", "B=x=y"}) || !asJSON {
		t.Errorf("%+v %v %v", o, asJSON, err)
	}
	t.Setenv("ARENA_MOCKAGENT_IMAGE", "")
	for _, bad := range [][]string{
		{"--agent-image", "a:1"},
		{"--image", "g:1"},
		{"--image", "g:1", "--agent-image", "a:1", "--ports", "70000"},
		{"--image", "g:1", "--agent-image", "a:1", "--env", "NOEQUALS"},
		{"--image", "g:1", "--agent-image", "a:1", "extra"},
	} {
		if _, _, err := parse(bad, &stderr); err == nil {
			t.Errorf("%v parsed", bad)
		}
	}
	t.Setenv("ARENA_MOCKAGENT_IMAGE", "env:1")
	if o, _, err := parse([]string{"--image", "g:1"}, &stderr); err != nil || o.AgentImage != "env:1" {
		t.Errorf("ARENA_MOCKAGENT_IMAGE: %+v %v", o, err)
	}
}

func TestRunUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"deploy"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "usage") {
		t.Errorf("code %d, %q", code, errOut.String())
	}
}
