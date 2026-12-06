# Assay (`assay-qa`)

**Spec-to-Proof Deterministic-First AI Testing Platform**

> **AI authors, triages, and proposes heals. Deterministic automation replays green runs at `$0` model cost. Humans approve every expectation change.**

Assay is an open-source (Apache-2.0) E2E testing CLI and visual authoring studio layered cleanly above [`agent-browser`](https://agent-browser.dev/introduction) (web / CDP automation) and [`agent-desktop`](https://agent-browser.dev/desktop) (OS accessibility / Electron automation), paired with a pluggable Decision-Model SPI (`TSD-MOD-05`).

---

## Why Assay?

| Approach | Authoring Without Code | Passing CI LLM Cost | Determinism & Trust | Web + Native/Electron | Zero Vendor Lock-In |
|---|---|---|---|---|---|
| **Manual QA** | Yes | High labor | High human judgment | Slow | Yes |
| **Playwright / Cypress** | No (Devs only) | `$0` | Deterministic (brittle selectors) | Partial | Yes |
| **Pure Agentic AI Runners** | Yes | High (`$$$/PR`) | Flaky / silent hallucinations | Rare | Often cloud-locked |
| **Assay** | **Yes (Studio + AC Gen)** | **`$0` on Hard passes** | **Deterministic-first + human-gated heals** | **Yes (`agent-browser` + `agent-desktop`)** | **Git specs + Pluggable Model SPI** |

---

## Architecture Overview

```mermaid
flowchart LR
    A["1. Author: Studio Stream / AC Generate / Explore"] --> B["2. Replay: agent-browser / agent-desktop ($0 LLM)"]
    B -->|Hard Pass| C["3. Proof Bundle: Scrubbed Evidence + AC Matrix + JUnit/SARIF"]
    B -->|Failure| D["4. Triage: Video, Diff, Console, HAR + ROLE-05"]
    D -->|UI Drift| E["5. Approval-Gated Heal: Analyst (Locator) / Lead (Expectation)"]
```

- **Deterministic Replay First (`ADR-001`):** Hard assertions (`text`, `url`, `network_status`, `console_zero_errors`, `a11y_zero_violations`, Core Web Vitals, pixel diff, desktop AX assertions) evaluate in Go at `$0` LLM cost.
- **Single Static Go Binary + Embedded React Studio (`ADR-002`):** Core CLI, runner, drivers, Model SPI, evidence scrubber, integrations, OpenTelemetry exporter, and Studio gateway ship in one static binary (`-tags embed_studio`) with Draft 2020-12 JSON Schemas in [`schemas/`](./schemas/).
- **Pluggable Intelligence (`TSD-MOD-05`):** Bind local OSS inference (`Ollama`, `vLLM`, `LM Studio`) or commercial APIs (`Gemini`, `Vertex AI`, `OpenAI`, `Anthropic`, `AWS Bedrock`, Vercel AI Gateway) behind strict role schemas (`ROLE-01`..`ROLE-07`), cost caps (`ASY-COST-CAP`), and ADR-009 prompt-injection nonces.
- **Two-Tier Human Governance (`ADR-007`):** `ROLE-06` self-healing drafts RFC 6902 JSON Patches with dry-run replay verification and requires explicit QA Analyst or QA Lead approval before mutating any spec.
- **Production Read-Only Containment:** Running with `--env production` enforces `metadata.readOnlySafe: true`, non-empty `--allowed-domains`, and read-only action policies (`ASY-DRV-POLICY`).

---

## Quickstart

### Installation

**Quick-install script (macOS & Linux):**

```bash
curl -fsSL https://raw.githubusercontent.com/assay-qa/assay/main/scripts/install.sh | sh
```

Optional environment variables: `ASSAY_VERSION=v0.1.0` and `ASSAY_INSTALL_DIR=/usr/local/bin`.

**Homebrew (macOS & Linux):**

```bash
brew install assay-qa/tap/assay
```

**Container (`ghcr.io/assay-qa/assay-runner`):**

```bash
docker run --rm ghcr.io/assay-qa/assay-runner:latest doctor
```

**Build from source:**

### Prerequisites

- **Go 1.27+** (or prebuilt static release binary from GitHub Releases)
- **Node 22+** (when building the embedded Studio SPA from source)
- [`agent-browser`](https://agent-browser.dev/introduction) (web execution)
- [`agent-desktop`](https://agent-browser.dev/desktop) (optional; native desktop & hybrid Electron execution)
- `ffmpeg` (optional; video & masked screenshot evidence capture)

### Build, Initialize & Run

```bash
# Build the assay binary with embedded Authoring Studio SPA -> ./bin/assay
make build-studio

# Or build the CLI-only binary quickly during development
make build

# Scaffold assay.config.json, tests/smoke.assay.json, and GitHub/GitLab CI workflow
./bin/assay init --driver web --ci github   # or --ci gitlab

# Check host driver & toolchain prerequisites
./bin/assay doctor

# Validate test specs and model config against canonical JSON schemas
./bin/assay validate assay.config.json examples/*.assay.json examples/templates/*/*.assay.json

# Or validate and execute the copy-paste GTM Hero Starter Suites end-to-end
./scripts/smoke-templates.sh

# Launch local Authoring Studio (SCR-01..SCR-05)
./bin/assay studio --base-url http://127.0.0.1:3000

# Draft specs from Acceptance Criteria (ROLE-01/ROLE-02) or explore routes (PRD-021)
./bin/assay generate --ac-file docs/ac.md --url http://127.0.0.1:3000 --config assay.config.json
./bin/assay explore --url http://127.0.0.1:3000 --allowed-domains 127.0.0.1

# Execute deterministic E2E suites with Evidence Bundles, JUnit/SARIF, Triage & OpenTelemetry
./bin/assay run \
  --parallel 4 \
  --evidence-dir .assay/evidence \
  --junit reports/junit.xml \
  --sarif reports/assay.sarif \
  --trace-out reports/spans.jsonl \
  --triage --config assay.config.json \
  "tests/**/*.assay.json"
```

---

## CLI Commands (`TSD-MOD-11`)

| Command | Purpose |
|---|---|
| `assay init` | Scaffold `assay.config.json`, starter specs (`web\|desktop\|hybrid`), and GitHub (`assay-qa/action@v1`) or GitLab (`assay-runner`) CI workflow |
| `assay doctor` | Verify host prerequisites (`agent-browser`, `agent-desktop`, `ffmpeg`) |
| `assay validate` | Validate `*.assay.json` (`assay.test.v1`) and `assay.config.json` (`assay.config.v1`) |
| `assay generate` | Draft and compile specs from ACs, PR diffs, and design screenshots via `ROLE-01`/`ROLE-02` |
| `assay explore` | Discover prioritized test outlines in bounded read-only mode (`--read-only`) |
| `assay run` | Execute specs (`$0` LLM on Hard passes) with JUnit/SARIF, PR summary, Slack alerts, and OTLP/`--trace-out` tracing |
| `assay studio` | Launch local Authoring Studio (`SCR-01`..`SCR-05`) & loopback-authenticated WebSocket proxy |
| `assay triage` | Classify failed Evidence Bundles via `ROLE-05` & rolling `FlakeScore` governance |
| `assay heal` | Propose, dry-run replay, and apply approval-gated `ROLE-06` RFC 6902 patch repairs |
| `assay coverage` | Compute AC traceability matrix (`ROLE-07`, `acRefs[]`, Jira/Linear outbound sync) |
| `assay bug` | File scrubbed Jira or Linear bug reports from a failed Evidence Bundle |
| `assay eval` | Run the 52-case multi-role golden eval harness (`golden\|triage\|soft\|all`, Macro-F1 & Soft FP/FN gates) |
| `assay gc` | Prune old local Evidence Bundles while retaining recent runs |
| `assay version` | Print CLI build version metadata |

---

## CI Integration & Container Distribution

### GitHub Action (`assay-qa/action@v1`)

```yaml
- uses: assay-qa/action@v1
  with:
    suite: 'tests/**/*.assay.json'
    env: 'staging'
    parallel: '4'
    triage-on-fail: 'true'
    post-pr-comment: 'true'
```

### GTM Hero Starter Suites (`examples/templates/`)

Ready-to-run starter templates (`BRD §6.1`) with an included local fixture server (`examples/templates/fixture-server.mjs`):

- **Next.js Auth + Checkout:** [`examples/templates/nextjs-auth-checkout/auth-checkout.assay.json`](./examples/templates/nextjs-auth-checkout/auth-checkout.assay.json) — masked credentials (`isSecret: true`), analytics abort mocks, promo calculation, and checkout verification.
- **Linear-Style Issue CRUD:** [`examples/templates/linear-crud/issue-crud.assay.json`](./examples/templates/linear-crud/issue-crud.assay.json) — issue creation (`POST` 201), state transition (`Todo -> In Progress`), and archive cleanup.
- **Electron Desktop Export:** [`examples/templates/electron-desktop-export/desktop-export.assay.json`](./examples/templates/electron-desktop-export/desktop-export.assay.json) — hybrid Electron CDP + native OS Save sheet automation.

Run the local smoke check across the templates via `./scripts/smoke-templates.sh`, or see [`examples/templates/README.md`](./examples/templates/README.md).

### CI Docker Image (`ghcr.io/assay-qa/assay-runner`)

Multi-arch (`linux/amd64`, `linux/arm64`) runner image bundling the static `assay` binary (with embedded Studio SPA), `agent-browser`, Chromium dependencies, `ffmpeg`, `xvfb`, and Apache-2.0/`NOTICE` attributions ([`Dockerfile`](./Dockerfile)).

---

## Repository Structure

```text
assay/
├── cmd/assay/            # Go CLI entrypoint
├── internal/
│   ├── cli/              # CLI subcommands, exit codes (0..3), JUnit/SARIF/PR summaries
│   ├── coverage/         # AC traceability matrix & ROLE-07 gap mapping (TSD-MOD-10)
│   ├── driver/           # BrowserDriver, DesktopDriver, HybridElectronBridge & ActionPolicy
│   ├── eval/             # 52-case multi-role golden evaluation corpus & safety/soft gates
│   ├── evidence/         # Secret redaction, HAR/screenshot masking & evidence.manifest.v1
│   ├── explore/          # Read-only exploration crawler & candidate outliner (PRD-021)
│   ├── generate/         # AC parser & ROLE-01/ROLE-02 durable locator compiler (ADR-004)
│   ├── heal/             # ROLE-06 RFC 6902 patching, dry-run replay & approval gates (ADR-007)
│   ├── integrations/     # Jira/Linear 1-click bugs, AC coverage sync & Slack Block Kit alerts
│   ├── model/            # Pluggable ModelProvider SPI, RoleRouter, config schema & nonces
│   ├── runner/           # Deterministic runner state machine (ADR-005 recovery)
│   ├── spec/             # assay.test.v1 loader & validator (TSD-MOD-02)
│   ├── studio/           # Studio REST/WS gateway & authenticated preview proxy (SCR-01..SCR-05)
│   ├── telemetry/        # OpenTelemetry OTLP/HTTP JSON & local JSONL span exporter (NFR-009)
│   ├── testfixture/      # Local HTTP/checkout fixtures for deterministic integration tests
│   ├── triage/           # ROLE-05 failure classification & rolling FlakeStore (TSD-MOD-08)
│   ├── verifier/         # Hard deterministic assertions + ROLE-03/ROLE-04 soft judges
│   └── version/          # Build version metadata injected at release build time
├── schemas/              # Draft 2020-12 JSON Schemas (assay.test.v1, roles.v1, assay.config.v1)
├── examples/             # Reference specs (web, desktop, hybrid-electron, production read-only)
├── studio/               # Authoring Studio React/TypeScript SPA (embedded via embed_studio tag)
├── docs/                 # Public architecture, DSL spec, and ADRs (ADR-001..011)
├── action.yml            # Composite GitHub Action (assay-qa/action@v1)
├── Dockerfile            # Multi-arch assay-runner CI container image
├── .goreleaser.yaml      # Cross-platform v0.1.0 release binary packaging config
├── Makefile
├── LICENSE               # Apache-2.0
└── NOTICE
```

---

## Documentation

- [Architecture & Module Map](./docs/architecture.md)
- [Test Spec DSL (`assay.test.v1`, `assay.config.v1`) & Error Taxonomy](./docs/spec-dsl.md)
- [v0.1.0 Golden Eval Benchmark Report (`52` Cases)](./docs/eval-benchmark-v0.1.0.md)
- [Architecture Decision Records (`ADR-001`..`ADR-011`)](./docs/adr/README.md)
- [Changelog](./CHANGELOG.md)
- [Contributing Guide](./CONTRIBUTING.md)
- [Security Policy](./SECURITY.md)

---

## License & Upstream Attribution

Assay is licensed under the [Apache License, Version 2.0](./LICENSE). See [NOTICE](./NOTICE) and [THIRD_PARTY_NOTICES.md](./THIRD_PARTY_NOTICES.md) for attribution notices covering upstream dependencies (`agent-browser`, `agent-desktop`, and vendored `axe-core`) when building container images or redistributable bundles.
