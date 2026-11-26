# Assay Architecture

Assay is a modular, deterministic-first testing platform layered cleanly above Vercel's [`agent-browser`](https://agent-browser.dev/introduction) (web / CDP automation) and [`agent-desktop`](https://agent-browser.dev/desktop) (OS accessibility automation) and below a pluggable Decision-Model SPI.

## Core Engineering Principles (S.P.O.R.T)

- **Specificity & Signal:** Green runs must be deterministic, explainable, and linked to acceptance criteria—zero silent or hallucinated passes.
- **Portability & Pluggability:** Zero vendor lock-in: tests live in Git (`assay.test.v1`), intelligence runs behind a pluggable SPI (local OSS or commercial BYOK), and drivers wrap `agent-browser` / `agent-desktop`.
- **Observability & Trust:** Evidence precedes explanation. Failures collect scrubbed video, contact sheets, snapshot diffs, console errors, and HAR logs before AI triage. Repairs are reviewable diffs, never silent mutations.
- **Repeatability & Economics:** Passing Hard-assertion runs execute deterministically at `$0` LLM cost.
- **Trajectory:** Frictionless local CLI & Studio experience with clean extension points for CI, team workflows, and governance gates.

## System Context

```mermaid
flowchart TB
    QA["QA Analyst / QA Lead"] --> STUDIO["Authoring Studio & Review UI (TSD-MOD-01)"]
    DEV["Developer / CI Pipeline"] --> CLI["Assay CLI & CI Adapter (TSD-MOD-11)"]

    STUDIO --> DSL["Test Spec DSL Compiler (TSD-MOD-02)"]
    CLI --> RUNNER["Deterministic Runner & State Machine (TSD-MOD-04)"]
    DSL --> RUNNER

    RUNNER --> VERIFIER["Verifier & Assertion Judge (TSD-MOD-06)"]
    RUNNER --> DRIVER["Driver Abstraction Layer (TSD-MOD-03)"]
    RUNNER --> EVID["Evidence Store & Scrubber (TSD-MOD-07)"]

    DRIVER --> AB["agent-browser CLI / MCP (Web & CDP)"]
    DRIVER --> AD["agent-desktop CLI / MCP (OS AX & Electron)"]

    RUNNER --> TRIAGE["Triage & Flake Engine (TSD-MOD-08)"]
    TRIAGE --> HEAL["Approval-Gated Self-Healer (TSD-MOD-09)"]
    EVID --> TRIAGE

    VERIFIER --> MODELS["Pluggable Model SPI & Router (TSD-MOD-05)"]
    TRIAGE --> MODELS
    HEAL --> MODELS

    MODELS --> LOCAL["Local OSS (Ollama / vLLM)"]
    MODELS --> CLOUD["Commercial APIs (Gemini / Vertex / OpenAI / Anthropic)"]
```

## Module Map (`TSD-MOD-01` .. `TSD-MOD-11`)

| Module ID | Go / TS Package | Responsibility |
|---|---|---|
| `TSD-MOD-01` | `studio/` + Go WS proxy | Pair-browsing live stream (`pacing: ack`), out-of-band Intent recorder, Assertion picker |
| `TSD-MOD-02` | `internal/spec` | Load, validate, and normalize `assay.test.v1` JSON specs |
| `TSD-MOD-03` | `internal/driver` | `BrowserDriver` (`agent-browser`), `DesktopDriver` (`agent-desktop`), `HybridElectronBridge` |
| `TSD-MOD-04` | `internal/runner` | Deterministic runner state machine (`ADR-005` safe-retry & recovery) |
| `TSD-MOD-05` | `internal/model` | Pluggable `ModelProvider` SPI (`ROLE-01`..`ROLE-07`), schemas, nonces, cost caps, 429/503 backoff |
| `TSD-MOD-06` | `internal/verifier` | Code-only Hard assertion evaluator + optional Soft AI judge (`default threshold 0.80`) |
| `TSD-MOD-07` | `internal/evidence` | HAR/log scrubbing + screenshot secret-box masking + `evidence.manifest.v1` |
| `TSD-MOD-08` | `internal/triage` | `ROLE-05` failure classification (`PRODUCT_BUG`, `UI_DRIFT`, `FLAKE`, `ENV_DATA`, `MODEL_ERROR`) & rolling `FlakeScore` |
| `TSD-MOD-09` | `internal/heal` | `ROLE-06` RFC 6902 patch drafting + Dry-Run replay + two-tier approval matrix (`ADR-007`) |
| `TSD-MOD-10` | `internal/coverage` *(planned)* | Acceptance Criteria traceability across `acRefs[]` & `ROLE-07` |
| `TSD-MOD-11` | `cmd/assay` + `internal/cli` | CLI subcommands, exit codes (`0..3`), JUnit/SARIF output, REST/WS server |

## Runner State Machine

```mermaid
stateDiagram-v2
    [*] --> INIT_SESSION : "Validate spec + apply env & auth"
    INIT_SESSION --> OBSERVE : "Session ready + recorder started"
    INIT_SESSION --> ABORTED : "Config / Auth / Perm error"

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
    TRIAGE_AI --> [*] : "Exit 1"
    PASS_RECORD --> [*] : "Exit 0"
    ABORTED --> [*] : "Exit 2"
```
