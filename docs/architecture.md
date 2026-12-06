# Assay Architecture

Assay is a modular, deterministic-first testing platform layered cleanly above Vercel's [`agent-browser`](https://agent-browser.dev/introduction) (web / CDP automation) and [`agent-desktop`](https://agent-browser.dev/desktop) (OS accessibility / Electron automation) and below a pluggable Decision-Model SPI.

## Core Engineering Principles (S.P.O.R.T)

- **Specificity & Signal:** Green runs are deterministic, explainable, and linked to acceptance criteria—zero silent or hallucinated passes.
- **Portability & Pluggability:** Zero vendor lock-in: tests live in Git (`assay.test.v1`), intelligence runs behind a pluggable SPI (local OSS or commercial BYOK), and drivers wrap `agent-browser` / `agent-desktop`.
- **Observability & Trust:** Evidence precedes explanation. Failures collect scrubbed video, contact sheets, snapshot diffs, console errors, and HAR logs before AI triage. OpenTelemetry spans (`assay.*`) trace run, step, and model cost boundaries.
- **Repeatability & Economics:** Passing Hard-assertion runs execute deterministically at `$0` LLM cost.
- **Trajectory:** Frictionless local CLI & Studio experience with native GitHub Action (`assay-qa/action@v1`), `assay-runner` container builds, and AC coverage gates.

## System Context

```mermaid
flowchart TB
    QA["QA Analyst / QA Lead"] --> STUDIO["Authoring Studio SCR-01..SCR-05 (TSD-MOD-01)"]
    DEV["Developer / CI Pipeline"] --> CLI["Assay CLI & CI Action (TSD-MOD-11)"]

    STUDIO --> GEN["AC Generate & Explore (ROLE-01 / ROLE-02)"]
    GEN --> DSL["Test Spec DSL Validator (TSD-MOD-02)"]
    CLI --> RUNNER["Deterministic Runner & State Machine (TSD-MOD-04)"]
    DSL --> RUNNER

    RUNNER --> VERIFIER["Hard & Soft Verifier (TSD-MOD-06)"]
    RUNNER --> DRIVER["Driver Layer + ActionPolicy (TSD-MOD-03)"]
    RUNNER --> EVID["Evidence Store & Scrubber (TSD-MOD-07)"]
    RUNNER --> OTEL["Telemetry OTLP / JSONL Exporter (NFR-009)"]

    DRIVER --> AB["agent-browser CLI / Daemon (Web & CDP)"]
    DRIVER --> AD["agent-desktop CLI (OS AX & Electron)"]

    RUNNER --> TRIAGE["Triage & Flake Engine (TSD-MOD-08)"]
    TRIAGE --> HEAL["Approval-Gated Self-Healer (TSD-MOD-09)"]
    TRIAGE --> INTG["Jira / Linear / Slack Integrations"]
    EVID --> TRIAGE
    EVID --> COV["AC Coverage Matrix (TSD-MOD-10)"]

    VERIFIER --> MODELS["Pluggable Model SPI & Router (TSD-MOD-05)"]
    GEN --> MODELS
    TRIAGE --> MODELS
    HEAL --> MODELS
    COV --> MODELS

    MODELS --> LOCAL["Local OSS (Ollama / vLLM / LM Studio)"]
    MODELS --> CLOUD["Cloud APIs (Gemini / Vertex / OpenAI / Anthropic)"]
```

## Module Map

| Module | Package(s) | Responsibility |
|---|---|---|
| `TSD-MOD-01` | `studio/` + `internal/studio` | Studio SPA (`SCR-01`..`SCR-05`), loopback bearer auth, WS frame pacing (`pacing: ack`), REST API |
| `TSD-MOD-02` | `internal/spec` | Load, validate, and normalize `assay.test.v1` specs with JSON-pointer diagnostics |
| `TSD-MOD-03` | `internal/driver` | `BrowserDriver` (`agent-browser`), `DesktopDriver` (`agent-desktop`), `HybridElectronBridge`, `ActionPolicy` |
| `TSD-MOD-04` | `internal/runner` | Deterministic runner state machine (`ADR-005` safe-retry & observe-recovery) |
| `TSD-MOD-05` | `internal/model` | `ModelProvider` SPI (`ROLE-01`..`ROLE-07`), `assay.config.v1` validation, ADR-009 nonces, cost caps |
| `TSD-MOD-06` | `internal/verifier` | Code-only Hard assertion evaluator (`$0` LLM) + `ROLE-03`/`ROLE-04` Soft judge (threshold `0.80`) |
| `TSD-MOD-07` | `internal/evidence` | HAR/log scrubbing, screenshot secret-box masking, `evidence.manifest.v1`, GC |
| `TSD-MOD-08` | `internal/triage` | `ROLE-05` failure classification (`PRODUCT_BUG`, `UI_DRIFT`, `FLAKE`, `ENV_DATA`) & rolling `FlakeScore` |
| `TSD-MOD-09` | `internal/heal` | `ROLE-06` RFC 6902 patch drafting, dry-run replay, two-tier Analyst/Lead approval matrix (`ADR-007`) |
| `TSD-MOD-10` | `internal/coverage` | AC traceability across `acRefs[]`, `ROLE-07` gap analysis, flake-aware release readiness |
| `TSD-MOD-11` | `cmd/assay` + `internal/cli` | CLI subcommands (`init`, `run`, `studio`, `generate`, `explore`, `triage`, `heal`, `coverage`, `bug`, `eval`, etc.), JUnit/SARIF, PR summary |
| `PRD-002` | `internal/generate` + `internal/explore` | AC/PR-diff/Figma-to-Spec generator & bounded read-only route explorer |
| `PRD-017/020` | `internal/integrations` | 1-click scrubbed Jira/Linear bug filing, AC coverage sync & deduplicated Slack alerts |
| `NFR-009` | `internal/telemetry` | Zero-overhead no-op default tracing with OTLP/HTTP JSON & local JSONL exporters |
| `SRS §9` | `internal/eval` | 52-case multi-role golden evaluation corpus & CI release gates |

## Authoring Studio Screens (`SCR-01`..`SCR-05`)

- **`SCR-01` Workspace & Spec Explorer:** Browse `*.assay.json` specs, AC coverage status, and recent runs.
- **`SCR-02` Pair-Browsing Recorder & Runner:** Live browser stream (`pacing: ack`), visual assertion picker, desktop mode, and step-by-step replay controls.
- **`SCR-03` Evidence & Triage Workbench:** Timeline playback, HAR/console errors, snapshot diffs, `ROLE-05` triage rationale, and 1-click Jira/Linear filing.
- **`SCR-04` Heal Proposal Review:** Side-by-side RFC 6902 patch diff, dry-run proof, and Analyst/Lead approval actions.
- **`SCR-05` AC Coverage & Flake Matrix:** Live traceability across ACs, test outcomes, quarantine controls, and provider sync.

## Deployment Topologies (`SRS §8`)

1. **Local Developer / Studio Workstation:** Static `assay` binary + local `agent-browser` / `agent-desktop` + optional local Ollama/LM Studio models.
2. **Containerized CI (`assay-runner`):** Multi-arch Debian image bundling `assay` (embedded SPA), `agent-browser`, Chromium deps, `ffmpeg`, and `xvfb`.
3. **GitHub Actions Composite (`assay-qa/action@v1`):** Zero-boilerplate PR execution, Evidence Bundle upload, and sticky Markdown PR comments.

## Runner State Machine

```mermaid
stateDiagram-v2
    [*] --> INIT_SESSION : "Validate spec + apply env & ActionPolicy"
    INIT_SESSION --> OBSERVE : "Session ready + recorder started"
    INIT_SESSION --> ABORTED : "Config / Auth / Policy error"

    OBSERVE --> ACT : "Deterministic Mode ($0 LLM)"
    ACT --> VERIFY_DELIVERY : "Driver responded"
    VERIFY_DELIVERY --> OBSERVE_RECOVERY : "outcome_unknown or retry=unsafe/unknown"
    VERIFY_DELIVERY --> OBSERVE : "STALE_REF & retry=safe"
    VERIFY_DELIVERY --> VERIFY_HARD : "Action delivered"

    OBSERVE_RECOVERY --> VERIFY_HARD : "Postcondition met"
    OBSERVE_RECOVERY --> FAIL_RECORD : "Postcondition missing (no blind retry)"

    VERIFY_HARD --> JUDGE_SOFT : "All Hard PASS & Soft exists"
    VERIFY_HARD --> NEXT_OR_DONE : "All Hard PASS & no Soft"
    VERIFY_HARD --> FAIL_RECORD : "Any Hard fails"

    JUDGE_SOFT --> NEXT_OR_DONE : "Soft PASS (conf >= 0.80)"
    JUDGE_SOFT --> FAIL_RECORD : "FAIL or NEEDS_REVIEW (< 0.80)"

    NEXT_OR_DONE --> OBSERVE : "Next step"
    NEXT_OR_DONE --> PASS_RECORD : "All steps done"

    FAIL_RECORD --> TRIAGE_AI : "Scrub Evidence -> invoke ROLE-05"
    TRIAGE_AI --> [*] : "Exit 1 / Exit 3 (quarantined)"
    PASS_RECORD --> [*] : "Exit 0"
    ABORTED --> [*] : "Exit 2"
```
