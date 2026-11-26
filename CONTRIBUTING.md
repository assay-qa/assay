# Contributing to Assay

Thank you for helping build Assay! We welcome bug reports, documentation improvements, test fixtures, schema refinements, and Go/TypeScript pull requests.

## Prerequisites

- **Go 1.23+** (standard library only in the current core; zero external Go dependencies required to build & test)
- **Git** and **Make**
- Optional for integration work: [`agent-browser`](https://agent-browser.dev/introduction), [`agent-desktop`](https://agent-browser.dev/desktop), `ffmpeg`

## Local Development Workflow

```bash
# Vet, test with race detector, and build ./bin/assay
make vet
make test
make build

# Validate example specs
make validate-examples
```

## Core Architecture Rules

1. **Schema-First Contract (`schemas/`):** Canonical JSON Schemas under [`schemas/`](./schemas/) are the source of truth shared between the Go core (`internal/`) and the Studio TypeScript/React frontend (`studio/`). When updating a spec, manifest, or model role payload, update the schema, Go types/validators, and examples together in the same PR.
2. **Deterministic-First Invariant (`ADR-001`):** Passing Hard assertions must execute with zero LLM calls. AI calls belong strictly to authoring (`ROLE-01`/`02`), explicitly badged `soft` checks (`ROLE-03`/`04`), failure triage (`ROLE-05`), heal patch drafting (`ROLE-06`), and coverage mapping (`ROLE-07`).
3. **Never Silent-Heal Expectations (`ADR-007`):** Any proposed patch modifying `assertions[].expected` or baselines MUST be tagged `EXPECTATION_CHANGE` and require explicit lead approval.
4. **Preserve Upstream Boundaries (`ADR-003`):** Integrate `agent-browser` and `agent-desktop` behind `internal/driver` adapters rather than duplicating CDP or OS accessibility tree walkers inside Assay.

## Pull Request Checklist

- All unit tests pass (`go test -race ./...`) and `go vet ./...` reports zero issues.
- Any new `.assay.json` fields include schema updates in [`schemas/assay.test.v1.json`](./schemas/assay.test.v1.json) and validator tests in [`internal/spec/`](./internal/spec/).
- Never commit API keys, local `.env` files, or unredacted HAR/screenshot artifacts.
- Keep PRs focused and follow our [Code of Conduct](./CODE_OF_CONDUCT.md).
