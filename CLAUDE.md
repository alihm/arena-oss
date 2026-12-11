# arena-oss

The public FluxArena code that customers run or read: the Arena Contract (spec and conformance suite), the agent, the
Go framework (Arena Server), the launcher, the schema compiler, the engine SDKs, the `arena` CLI, the MCP tools, our
image Dockerfiles and the examples (Project Structure › arena-oss). Apache-2.0. Module path
`github.com/runonflux/arena-oss`; hosted at `alihm/arena-oss` until it moves to `runonflux` (plan P1.0 D4).

## Before any work

1. The plans live in the private `arena` repository: `../arena/docs/plans/`. Read `README.md` there, then the plan of
   your milestone (Contract 1.0 is P1.2 T01). Never start a blocked task or guess an unknown.
2. Plan before build: when asked for a plan, deliver it and stop. A bare "continue" is not approval to implement.
3. Work inside the dev container (`.devcontainer/`), or after `make bootstrap` on Linux. Run `make doctor` first.
   `tools/versions.env`, `bootstrap.sh` and `doctor.sh` are identical to arena's; change both repositories together.

## Commands

`make doctor`, `make gen`, `make gen-check`, `make lint`, `make test MOD=<component>`, `make build`, and `make check`,
which runs them all: the gate before every push. There is no CI for now (arena plan P1.0 D24): run it in the dev
container on the committed tree. A step with nothing to test prints SKIPPED and is listed when `make check` ends
(arena plan P1.0 D27).

## Rules

- **Public code:** nothing here may hold secrets, staff tools or cross-tenant logic; that belongs in `arena`.
- **Contracts first:** change `contract/` (reviewed by its owners and arena's) before the agent or SDKs that implement
  it. Breaking changes follow Architecture › Code generation and releases.
- **The specs are the source:** edit `contract/openapi/*.yaml`, then `make gen`; never edit `contract/schemas/`, the
  `*.gen.go` files, `contract/ts/src/gen/` or `contract/csharp/Generated/` (arena plan P1.2 D8). The agent's NATS
  messages, `agent/natsapi/*.pb.go`, come from arena's `api/proto/agent` through arena's `make gen` (arena plan P1.2 D10).
- **No hard-coded tunables** in the agent: its settings arrive over NATS from arena's `settings` service.
- **Human review** for the paths in `CODEOWNERS`.
- **Git:** a feature branch, small commits ending with the co-author line; push only after `make check` passes; never
  push or merge to `main` without the owner's go-ahead.
