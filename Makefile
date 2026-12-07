# Targets: plan P1.0 D7, the same as arena's. Toolchain: tools/versions.env (identical to arena's; make doctor checks).
SHELL := bash
.DEFAULT_GOAL := help

include tools/versions.env

export PATH := $(CURDIR)/.tools/bin:$(CURDIR)/.tools/go/bin:$(CURDIR)/.tools/node/bin:$(PATH)
export GOTOOLCHAIN := local

# MOD=<path> limits tests to one component, e.g. MOD=agent or MOD=contract/testkit.
PKGS := $(if $(MOD),./$(MOD)/...,./...)

.PHONY: help bootstrap doctor sources sources-check gen gen-check lint test e2e ui ui-visual ui-a11y build check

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

gen: ## Generate code from contract/ (P1.2 T01)
	@if [[ -f buf.gen.yaml ]]; then buf generate; else echo "gen: nothing to generate yet (P1.2 T01)"; fi

gen-check: gen ## Fail if make gen changes any file
	@if [[ -n "$$(git status --porcelain)" ]]; then git status --short; echo "gen-check: make gen changed files; commit them"; exit 1; fi

lint: ## golangci-lint
	golangci-lint run ./...

test: ## Unit and conformance tests (MOD= for one component)
	go test -race -count=1 $(PKGS)

e2e: ## Nothing to do: flow tests live in arena
	@echo "e2e: flow tests live in arena (test/e2e)"

ui: ## Nothing to do: no UI in arena-oss
	@echo "ui: no UI in arena-oss"

ui-visual: ## Nothing to do: no UI in arena-oss
	@echo "ui-visual: no UI in arena-oss"

ui-a11y: ## Nothing to do: no UI in arena-oss
	@echo "ui-a11y: no UI in arena-oss"

build: ## Build the commands (cli, agent) into bin/
	@if compgen -G 'cli/*.go' >/dev/null || compgen -G 'agent/cmd/*/*.go' >/dev/null; then go build -o bin/ ./...; \
	else echo "build: no binaries yet (P1.2)"; fi

check: doctor gen-check lint test build ## The gate before every push (arena plan P1.0 D24): doctor, gen-check, lint, test, build
	@echo "check: passed; the branch may be pushed"
