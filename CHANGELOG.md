# Changelog

All notable changes to Assay (`assay-qa`) are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.0] - 2026-12-05

First public open-source release of Assay OSS Core (`Apache-2.0`).

### Added
- **Deterministic-First Runner & Verifier (`ADR-001`, `ADR-005`)**
  - `$0`-LLM deterministic execution engine with step-level recovery (`--step`), test-level retries (`--retries` / `FLAKY_PASS`), and `--parallel` worker pool execution.
  - Hard deterministic assertions: `text_*`, `url_matches`, `network_status`, `console_zero_errors`, `page_zero_errors`, `a11y_zero_violations`, `vitals_threshold`, `pixel_diff`, and `desktop_prop`.
  - Soft AI judges (`ROLE-03` / `ROLE-04`) with `--strict-soft` enforcement and multimodal image attachments.
  - JUnit XML, SARIF 2.1.0, and canonical CLI exit codes (`0` pass, `1` test failure, `2` config/infra error, `3` quarantined-only failure with `--allow-quarantined-pass`).
- **Drivers, Video Sync & Production Containment (`TSD-MOD-03`, `ADR-010`)**
  - `BrowserDriver` (`agent-browser`), `DesktopDriver` (`agent-desktop`), and `HybridElectronBridge` with CLI & Studio dispatch.
  - Scrubbed Evidence Bundles (`evidence.manifest.v1`) with secret redaction, HAR/log scrubbing, screenshot masking, and synchronized video capture.
  - Production Read-Only Mode (`--env production`) enforcing `metadata.readOnlySafe: true`, non-empty `--allowed-domains`, and `ASY-DRV-POLICY` action containment.
- **Pluggable Model SPI & AI Workflows (`TSD-MOD-05`, `ADR-004`, `ADR-007`, `ADR-009`)**
  - ModelProvider SPI and `RoleRouter` supporting local OSS inference (`Ollama`, `vLLM`, `LM Studio`) and cloud APIs (`Gemini`, `Vertex AI`, `OpenAI`, `Anthropic`, Vercel AI Gateway) with `assay.config.v1` JSON schema validation.
  - Cost cap circuit breaker (`ASY-COST-CAP`) and ADR-009 prompt-injection nonce isolation.
  - `assay generate` (`ROLE-01`/`ROLE-02` AC-to-test & multimodal compiler), `assay explore` (bounded read-only candidate discovery), `assay triage` (`ROLE-05` + rolling `FlakeStore`), approval-gated `assay heal` (`ROLE-06` RFC 6902 JSON Patches with dry-run replay verification), `assay coverage` (`ROLE-07` AC traceability matrix), and the 52-case multi-role `assay eval` harness.
- **Embedded Authoring Studio (`ADR-002`, `ADR-011`)**
  - React/TypeScript Studio SPA (`SCR-01`..`SCR-05`) embedded directly into the static Go binary via `-tags embed_studio`, served behind a loopback-authenticated HTTP/WebSocket proxy (`assay studio`).
- **Integrations, Telemetry & Release Distribution (`NFR-009`, `NFR-010`, `UNV-01`)**
  - Jira & Linear 1-click scrubbed bug filing (`assay bug`), outbound AC coverage push sync, and Slack Block Kit run notifications.
  - OpenTelemetry OTLP/HTTP JSON exporter and local JSONL span writer (`--trace-out`).
  - Composite GitHub Action (`assay-qa/action@v1`) with sticky Markdown PR summary comments and GitLab CI template via `assay init`.
  - Cross-platform GoReleaser v2 binaries (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`), SHA-256 `checksums.txt`, multi-arch `ghcr.io/assay-qa/assay-runner` container image, and quick-install script (`scripts/install.sh`).
