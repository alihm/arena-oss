# Targets: plan P1.0 D7, the same as arena's. Toolchain: tools/versions.env (identical to arena's; make doctor checks).
SHELL := bash
.DEFAULT_GOAL := help

include tools/versions.env

export PATH := $(CURDIR)/.tools/bin:$(CURDIR)/.tools/go/bin:$(CURDIR)/.tools/node/bin:$(PATH)
export GOTOOLCHAIN := local
# The .NET SDK and Kiota (arena-oss's C# contract clients, plan P1.2 T01): no telemetry, first-run text or hints.
export DOTNET_CLI_TELEMETRY_OPTOUT := 1
export DOTNET_NOLOGO := 1
export DOTNET_SKIP_FIRST_TIME_EXPERIENCE := 1
export KIOTA_TUTORIAL_ENABLED := false

# MOD=<path> limits tests to one component, e.g. MOD=agent or MOD=contract/testkit.
PKGS := $(if $(MOD),./$(MOD)/...,./...)

.PHONY: help bootstrap doctor sources sources-check gen gen-check lint test e2e ui ui-visual ui-a11y build image-probe image-mockagent image-agent image-sample check check-reset

# A step of `make check` with nothing to test yet prints SKIPPED and is listed again when check ends, so a pass
# never hides an empty layer (arena plan P1.0 D27).
SKIPPED := bin/.check-skipped
skip = mkdir -p bin && echo "SKIPPED $(1): $(2)" | tee -a $(SKIPPED)

help: ## List the targets
	@grep -hE '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/' | expand -t 16

bootstrap: ## Install the pinned toolchain into .tools/ (outside the dev container)
	tools/bootstrap.sh

doctor: ## Check every tool against tools/versions.env, and Docker
	@tools/doctor.sh

sources: ## Nothing to do: arena-oss cites no pinned Flux sources
	@echo "sources: nothing to do in arena-oss (the pinned Flux sources are checked out from arena)"

sources-check: ## Nothing to do: arena-oss cites no pinned Flux sources
	@echo "sources-check: nothing to do in arena-oss"

KIOTA := kiota generate -l CSharp --clean-output --exclude-backward-compatible --log-level Warning

gen: ## Generate from contract/openapi: JSON Schemas, the Go client and server, the TypeScript and C# clients (P1.2 T01)
	go run ./tools/genschema
	cd contract/agentapi && go tool oapi-codegen -config oapi-codegen.yaml ../openapi/agent.yaml
	cd contract/controlapi && go tool oapi-codegen -config oapi-codegen.yaml ../openapi/control.yaml
	cd contract/ts && npm ci --no-audit --no-fund --silent && npm run -s gen
	$(KIOTA) -d contract/openapi/agent.yaml -o contract/csharp/Generated/Agent -c AgentClient -n FluxArena.Contract.Agent >/dev/null
	$(KIOTA) -d contract/openapi/control.yaml -o contract/csharp/Generated/Control -c ControlClient -n FluxArena.Contract.Control >/dev/null

gen-check: gen ## Fail if make gen changes any file
	@if [[ -n "$$(git status --porcelain)" ]]; then git status --short; echo "gen-check: make gen changed files; commit them"; exit 1; fi

lint: ## vacuum on the contract's specs (every warning fails), golangci-lint
	for spec in contract/openapi/agent.yaml contract/openapi/control.yaml; do \
	  vacuum lint -r contract/openapi/vacuum.yaml --fail-severity warn -d --no-banner --no-style "$$spec" || exit 1; done
	golangci-lint run ./...

test: ## Unit and conformance tests (MOD= for one component); the conformance suite's tests use Docker
	go test -race -count=1 $(PKGS)

e2e: ## Nothing to do: flow tests live in arena
	@echo "e2e: flow tests live in arena (test/e2e)"

ui: ## Nothing to do: no UI in arena-oss
	@echo "ui: no UI in arena-oss"

ui-visual: ## Nothing to do: no UI in arena-oss
	@echo "ui-visual: no UI in arena-oss"

ui-a11y: ## Nothing to do: no UI in arena-oss
	@echo "ui-a11y: no UI in arena-oss"

build: ## Build the commands into bin/ (the CLI as bin/arena, the agent as bin/agent, the example game as bin/echo-game and bin/echo-client), and the contract's TypeScript and C# clients
	go build -o bin/arena ./cli
	go build -o bin/agent ./agent/cmd/agent
	go build -o bin/ ./contract/testkit/cmd/... ./images/...
	go build -o bin/echo-game ./examples/echo-game
	go build -o bin/echo-client ./examples/echo-game/client
	cd contract/ts && npm ci --no-audit --no-fund --silent && npm run -s build
	dotnet build contract/csharp -c Release -v quiet

PROBE_VERSION = $(shell tr -d '[:space:]' < images/probe/VERSION)

image-probe: ## Build the staging probe image locally as arena:probe-<version> (arena plan P1.1 T12); CI publishes it (D30)
	docker build -q --platform linux/amd64 --build-arg GO_VERSION=$(GO_VERSION) -f images/probe/Dockerfile -t arena:probe-$(PROBE_VERSION) .

MOCKAGENT_VERSION = $(shell tr -d '[:space:]' < images/mockagent/VERSION)

image-mockagent: ## Build the conformance suite's mock agent locally as arena:mockagent-<version> (P1.2 T02); CI publishes it (D11)
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) -f images/mockagent/Dockerfile -t arena:mockagent-$(MOCKAGENT_VERSION) .

AGENT_VERSION = $(shell tr -d '[:space:]' < images/agent/VERSION)

image-agent: ## Build the agent locally as arena:agent-<version> (P1.2 T03, T04); CI publishes it (T08)
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(AGENT_VERSION) -f images/agent/Dockerfile -t arena:agent-$(AGENT_VERSION) .

SAMPLE_VERSION = $(shell tr -d '[:space:]' < images/sample/VERSION)

image-sample: ## Build the sample game and its test client locally as arena:sample-<version> and arena:sample-client-<version> (P1.2 T08); CI publishes them
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --target game -f images/sample/Dockerfile -t arena:sample-$(SAMPLE_VERSION) .
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --target client -f images/sample/Dockerfile -t arena:sample-client-$(SAMPLE_VERSION) .

check: check-reset doctor gen-check lint test build ## The gate before every push (arena plan P1.0 D24): doctor, gen-check, lint, test, build; lists skipped steps (D27)
	@if [ -s $(SKIPPED) ]; then n=$$(wc -l < $(SKIPPED)); echo "check: $$n step(s) tested nothing:"; sed 's/^/  /' $(SKIPPED); fi
	@echo "check: passed; the branch may be pushed"

check-reset:
	@rm -f $(SKIPPED)
