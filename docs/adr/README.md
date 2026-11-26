# Architecture Decision Records (`ADR-001` .. `ADR-011`)

These records document the foundational engineering decisions for Assay.

| ADR ID | Decision | Summary & Consequences |
|---|---|---|
| `ADR-001` | **Deterministic Replay by Default (`$0` LLM passing runs)** | Eliminates non-deterministic passes and cuts CI AI cost dramatically. LLMs run only during authoring, explicit `soft` assertions, failure triage, and heal drafting. |
| `ADR-002` | **Go Core CLI/Runner/Server + TypeScript/React Studio UI** | CLI, runner, driver adapters, pluggable `ModelProvider` SPI, evidence scrubber, and Studio loopback proxy ship as a single static **Go binary** (`assay`). TypeScript + React (`studio/`) powers the embedded Studio SPA, sharing canonical JSON Schemas in [`../../schemas/`](../../schemas/). |
| `ADR-003` | **Integrate `agent-browser` & `agent-desktop` via CLI `--json` + MCP** | Avoids rewriting CDP or OS accessibility tree code and tracks upstream releases cleanly. |
| `ADR-004` | **Compile Snapshot Refs to Multi-Signal Locator Chains** | Ephemeral refs (`@eN`, `@snap:eN`) are compiled into ordered fallback locator chains (`testid` -> `role+name` -> `label` -> `native_id` -> `hint` -> CSS/XPath) resolved deterministically at runtime. |
| `ADR-005` | **Respect `disposition.retry` & `outcome_unknown` Strictly** | Mutating actions returning `outcome_unknown` or `disposition.retry == "unsafe" \| "unknown"` never blind-retry; the runner must transition to `OBSERVE_RECOVERY` first. |
| `ADR-006` | **Mandatory Dual-Layer Privacy & Evidence Redaction Pipeline** | Scrub auth headers, cookies, and token payloads from HARs and logs, and mask secret-tagged field bounding boxes in screenshots before persistence, AI triage, or upload. |
| `ADR-007` | **Two-Tier Human Approval Gate for Self-Healing** | Locator-only repairs (`LOCATOR_UPDATE`, `STEP_SPLIT`) require Analyst approval; changing assertions or baselines (`EXPECTATION_CHANGE`) requires Lead approval (`403 ASY-AUTH-LEAD_REQ` otherwise). |
| `ADR-008` | **Git-Native Portable Test Specs (`*.assay.json`)** | Tests live beside application code in Git for branch-scoped evolution, PR diff reviews of heals, and zero vendor lock-in. |
| `ADR-009` | **Prompt-Injection Defense via `--content-boundaries` + Output Caps** | All model-bound DOM/AX evidence is wrapped in CSPRNG nonce boundaries (`AGENT_BROWSER_PAGE_CONTENT nonce=...`) with system instructions treating page content strictly as untrusted data. |
| `ADR-010` | **Desktop Video Capture via External Synchronized Recorder** | DesktopDriver pairs OS screen/Xvfb `ffmpeg` recording with `agent-desktop trace show` timestamps and screenshot masking. |
| `ADR-011` | **Studio Loopback WebSocket Proxy & Out-of-Band Snapshot Tap** | `assay studio` binds strictly to `127.0.0.1:<port>`, validates exact `Host` (`127.0.0.1:<port>`) and exact `Origin` (`http://127.0.0.1:<port>`) against CSWSH and DNS rebinding, issues a per-launch 256-bit CSPRNG token exchanged for an `HttpOnly; SameSite=Strict` cookie + single-use WS ticket, relays `pacing: ack` (`seq`/`ack`) 1:1, and correlates pointer/key inputs out-of-band against `snapshot -i -c --json` to avoid CSP-fragile page script injection. |
