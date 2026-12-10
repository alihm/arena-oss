// Command arena is the FluxArena CLI (Project Structure › arena-oss). It has one command so far:
//
//	arena contract test --image <ref> --agent-image <ref> [--ports 7001,7002] [--env KEY=VALUE]... [--json]
//
// runs the Arena Contract's conformance suite, levels 0 and 1 (contract/conformance, arena plan P1.2 T02), against a
// game image on this machine's Docker and prints the report. --agent-image is the mock agent image (images/mockagent);
// ARENA_MOCKAGENT_IMAGE sets it too. It exits 0 when the game passes, 1 when a check fails or could not run, and 2
// when the suite itself cannot run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/runonflux/arena-oss/contract/conformance"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

const usage = "usage: arena contract test --image <ref> --agent-image <ref> [--ports 7001,7002] [--env KEY=VALUE]... [--json]"

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "contract" || args[1] != "test" {
		_, _ = fmt.Fprintln(stderr, usage)
		return 2
	}
	o, asJSON, err := parse(args[2:], stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "arena: %v\n%s\n", err, usage)
		return 2
	}
	o.Log = stderr
	r, err := conformance.Run(ctx, o)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "arena:", err)
		return 2
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r)
	} else {
		_, _ = fmt.Fprint(stdout, r.String())
	}
	if !r.Passed() {
		return 1
	}
	return 0
}

// envList is the repeatable --env flag.
type envList []string

func (e *envList) String() string { return strings.Join(*e, ",") }

func (e *envList) Set(v string) error {
	if !strings.Contains(v, "=") {
		return fmt.Errorf("--env %q is not KEY=VALUE", v)
	}
	*e = append(*e, v)
	return nil
}

func parse(args []string, stderr io.Writer) (conformance.Options, bool, error) {
	fs := flag.NewFlagSet("arena contract test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o conformance.Options
	var env envList
	ports := fs.String("ports", "", "the container ports the build declares, comma-separated (default 7001)")
	fs.StringVar(&o.Image, "image", "", "the game image to check")
	fs.StringVar(&o.AgentImage, "agent-image", os.Getenv("ARENA_MOCKAGENT_IMAGE"), "the mock agent image (images/mockagent)")
	fs.Var(&env, "env", "an environment variable of the build, KEY=VALUE (repeatable)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return o, false, err
	}
	if fs.NArg() > 0 {
		return o, false, fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	if o.Image == "" {
		return o, false, errors.New("--image is required")
	}
	if o.AgentImage == "" {
		return o, false, errors.New("--agent-image (or ARENA_MOCKAGENT_IMAGE) is required until the images have a public home (arena plan P1.2 D11)")
	}
	if *ports != "" {
		for p := range strings.SplitSeq(*ports, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil || n < 1 || n > 65535 {
				return o, false, fmt.Errorf("--ports: %q is not a port", p)
			}
			o.Ports = append(o.Ports, n)
		}
	}
	o.Env = env
	return o, *asJSON, nil
}
