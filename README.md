# Assay (`assay-qa`)

**Spec-to-Proof Deterministic-First AI Testing Platform**

> **AI authors, triages, and proposes heals. Deterministic automation replays green runs at `$0` model cost. Humans approve every expectation change.**

Assay is an open-source (Apache-2.0) E2E testing CLI and QA studio layered cleanly above [`agent-browser`](https://agent-browser.dev/introduction) (web / CDP automation) and [`agent-desktop`](https://agent-browser.dev/desktop) (OS accessibility / Electron automation), paired with a pluggable Model Provider SPI (`TSD-MOD-05`).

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
    A["1. Author: Studio Stream or Acceptance Criteria"] --> B["2. Replay: agent-browser / agent-desktop ($0 LLM)"]
    B -->|Hard Pass| C["3. Proof Bundle: Scrubbed Evidence + AC Link"]
    B -->|Failure| D["4. Triage: Video, Diff, Console, HAR + ROLE-05"]
    D -->|UI Drift| E["5. Approval-Gated Heal: Analyst (Locator) / Lead (Expectation)"]
```

- **Deterministic Replay First (`ADR-001`):** Hard assertions (`text`, `url`, `http_status`, `console_zero_errors`, `a11y`, `vitals`, pixel diff) evaluate in Go without invoking any LLM.
- **Single Static Go Binary + React Studio (`ADR-002`):** Core CLI, runner, driver adapters, pluggable Model SPI, evidence scrubber, and Studio gateway are implemented in Go, with canonical JSON Schemas in [`schemas/`](./schemas/) bridging Go structs and the TypeScript/React Studio UI ([`studio/`](./studio/)).
- **Pluggable Intelligence (`TSD-MOD-05`):** Bind local OSS inference (`Ollama`, `vLLM`, `llama.cpp`) or commercial BYOK/cloud APIs (`Gemini`, `Vertex AI`, `OpenAI`, `Anthropic`, `Bedrock`, Vercel AI Gateway) behind strict JSON contracts and prompt-injection nonces (`ADR-009`).
- **Two-Tier Human Governance (`ADR-007`):** AI self-healing proposes minimal RFC 6902 JSON Patches; it never weakens or auto-commits assertion expectations without explicit human approval.

---

## Quickstart (CLI Skeleton)

### Prerequisites

- **Go 1.23+** (tested on Go 1.27)
- [`agent-browser`](https://agent-browser.dev/introduction) (web execution)
- [`agent-desktop`](https://agent-browser.dev/desktop) (optional; desktop & hybrid Electron execution)
- `ffmpeg` (optional; video & masked screenshot evidence capture)

### Build & Run

```bash
# Build the assay CLI binary -> ./bin/assay
make build

# Check host driver & toolchain prerequisites
./bin/assay doctor

# Validate Assay test specs against the canonical assay.test.v1 contract
./bin/assay validate examples/web-checkout-promo.assay.json examples/hybrid-electron-export.assay.json

# Run Go unit tests
make test
```

*(Note: `init`, `run`, `studio`, `triage`, `heal`, `coverage`, and `eval` are actively being built in Phase 1 following `doctor` and `validate`.)*

---

## Repository Structure

This repository is the Apache-2.0 open-source core monorepo:

```text
assay/
├── cmd/assay/            # Go CLI entrypoint
├── internal/
│   ├── cli/              # CLI commands, exit codes (0..3), diagnostics
│   ├── spec/             # assay.test.v1 loader & validator (TSD-MOD-02)
│   ├── driver/           # BrowserDriver & DesktopDriver contracts (TSD-MOD-03)
│   ├── runner/           # Deterministic runner state machine (TSD-MOD-04)
│   ├── model/            # Pluggable ModelProvider SPI & RoleRouter (TSD-MOD-05)
│   ├── verifier/         # Hard & Soft assertion evaluator (TSD-MOD-06)
│   ├── evidence/         # Redaction & evidence manifest pipeline (TSD-MOD-07)
│   ├── triage/           # Failure triage & rolling flake score (TSD-MOD-08)
│   ├── heal/             # Patch risk classification & approval gates (TSD-MOD-09)
│   └── version/          # Build version metadata
├── schemas/              # Canonical Draft 2020-12 JSON Schemas (Go <-> TS contract)
├── examples/             # Validated reference *.assay.json specs
├── studio/               # Authoring Studio React/TypeScript SPA (embedded in binary)
├── docs/                 # Public architecture, DSL spec, and ADRs (ADR-001..011)
├── Makefile
├── LICENSE               # Apache-2.0
└── NOTICE
```

---

## Documentation

- [Architecture & Module Map](./docs/architecture.md)
- [Test Spec DSL (`assay.test.v1`) & Error Taxonomy](./docs/spec-dsl.md)
- [Architecture Decision Records (`ADR-001`..`ADR-011`)](./docs/adr/README.md)
- [Contributing Guide](./CONTRIBUTING.md)
- [Security Policy](./SECURITY.md)

---

## License & Upstream Attribution

Assay is licensed under the [Apache License, Version 2.0](./LICENSE). See [NOTICE](./NOTICE) for attribution notices covering upstream dependencies when building container images or redistributable bundles.
