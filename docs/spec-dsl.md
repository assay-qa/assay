# Assay Spec DSL (`assay.test.v1`), Model Config (`assay.config.v1`) & Error Taxonomy

## Test Spec Contract (`assay.test.v1`)

Every test file is a Git-versioned JSON document validated against [`../schemas/assay.test.v1.json`](../schemas/assay.test.v1.json):

- `schemaVersion`: Must be `"assay.test.v1"`.
- `driver`: `"web"`, `"desktop"`, or `"hybrid-electron"`.
- `metadata`: Includes `acRefs[]` (linking specs to acceptance criteria), `tags[]`, and `readOnlySafe` (required when `--env production` is active).
- `environment`: Configures `baseUrlVar`, `allowedDomains[]`, `authProfile`, `authStatePath`, `authMode` (`auto|auth-login|vault|state`), `appName`/`desktopArgs`/`cleanupCloseApp`, and declarative `networkMocks[]`. When `allowedDomains` is active (`--allowed-domains` / `--env production`), Assay enforces `SRS-005` isolation by auto-selecting vault `auth login` over `--state` and surfacing `ASY-DRV-POLICY` guidance on conflicts.
- `steps[]`: Non-empty list of steps with unique IDs, `driverTarget` (`"web"` or `"desktop"`), `surface` (optional native desktop window/sheet/dialog scope), and mandatory plain-English `intent`.
- `target`: Multi-signal locator chain (`primary` + ordered `fallbacks[]`) using `testid`, `role`, `label`, `placeholder`, `native_id`, `desktop_role_name`, `hint`, `css`, `xpath`, or `text`.
- `assertions[]`:
  - `mode: "hard"`: Evaluated strictly in Go at `$0` LLM cost (`text_equals`, `text_contains`, `element_visible`, `url_matches`, `network_status`, `console_zero_errors`, `page_zero_errors`, `a11y_zero_violations`, `vitals_threshold`, `pixel_diff_within`, `desktop_window_exists`, `desktop_surface_present`, `desktop_notification_text`, `desktop_ax_text_equals`).
  - `mode: "soft"`: Evaluated via `ROLE-03` (`visual_judge`, `visual_diff`, `layout_check`), `ROLE-04` (`soft_semantic`, `semantic_judge`), or composite (`composite_soft`, `visual_and_semantic`) only when all Hard assertions pass. Default confidence threshold is `0.80`; lower confidence or disagreement transitions to `NEEDS_REVIEW`, never silent `PASS`.

Reference examples in [`../examples/`](../examples/):
- [`web-checkout-promo.assay.json`](../examples/web-checkout-promo.assay.json) — Web checkout, network mocking, hard & soft assertions.
- [`hybrid-electron-export.assay.json`](../examples/hybrid-electron-export.assay.json) — Hybrid Electron CDP webview + native OS save sheet.
- [`desktop-settings-persistence.assay.json`](../examples/desktop-settings-persistence.assay.json) — Native desktop workflow using `desktop_role_name` + `native_id`.
- [`production-readonly-smoke.assay.json`](../examples/production-readonly-smoke.assay.json) — Production read-only health check (`readOnlySafe: true`, `allowedDomains`, `a11y_zero_violations`).

---

## Model Config Contract (`assay.config.v1`)

`assay.config.json` is validated against [`../schemas/assay.config.v1.json`](../schemas/assay.config.v1.json) (`assay validate assay.config.json`):

- `schemaVersion`: `"assay.config.v1"`.
- `providers`: Named backends (`ollama`, `openai-compat`, `gemini`, `vertex`, `anthropic`, `bedrock`, etc.) with `model`, `baseUrl`, `apiKeyEnv`, `region`, `timeoutMs`, and token `pricing`.
- `roles`: Binds `ROLE-01`..`ROLE-07` to a `primary` provider and ordered `fallbacks[]`.
- `budget`: Enforces `maxUsdPerRun`, `maxTriagePerRun`, and `maxTokensPerCall`.

---

## Production Read-Only & Observability Flags

- **Production Containment & Auth Parity:** `assay run --env production --allowed-domains app.example.dev --action-policy production ...` enforces `metadata.readOnlySafe == true`, domain allowlisting, read-only action policies, and `SRS-005` vault `auth login` isolation (`--auth-state` / `--auth-mode` overrides).
- **OpenTelemetry Spans:** Pass `--otel-endpoint <url>` (or set `OTEL_EXPORTER_OTLP_ENDPOINT`) and/or `--trace-out <path.jsonl>` to emit correlated `assay.run` → `assay.step` → `assay.model.invoke` spans tagged with `assay.run_id`, `assay.test_id`, `assay.step_id`, `assay.driver`, `assay.ai_invoked`, `assay.role_id`, `assay.model_id`, `assay.tokens_in`, `assay.tokens_out`, and `assay.cost_usd`. Disabled by default with zero network overhead.

---

## CLI Exit Codes

| Exit Code | Meaning |
|---|---|
| `0` | All active tests/checks passed |
| `1` | One or more tests failed (`PRODUCT_BUG`, `UI_DRIFT`, or assertion/eval gate failure) |
| `2` | Configuration, schema validation (`ASY-SCHEMA-001`), policy/permission, or infrastructure error |
| `3` | Only `QUARANTINED` tests failed (when `--allow-quarantined-pass` is set) |

---

## Canonical Error Codes (`ASY-*`)

| Code | Category | Meaning |
|---|---|---|
| `ASY-SCHEMA-001` | Config / DSL | Invalid `assay.test.v1` or `assay.config.v1` field with JSON pointer path |
| `ASY-DRV-TIMEOUT` | Driver | Exceeded step or wait budget (`page_wedged` / `TIMEOUT`) |
| `ASY-RUN-LOCATOR` | Replay | All fallback locators failed or element obscured |
| `ASY-DRV-POLICY` | Policy | `POLICY_DENIED` (`requiresHeaded: true`, domain blocklist, or write verb in read-only mode) |
| `ASY-SEC-REDACT` | Security | Evidence scrubber failed to parse HAR or verify secret redaction |
| `ASY-MOD-SCHEMA` | Model SPI | Model returned malformed JSON or ungrounded `citedEvidenceIds` |
| `ASY-COST-CAP` | Budget | Per-run token, triage count, or USD ceiling reached |
| `ASY-AUTH-LEAD_REQ` | Approval Gate | Non-Lead attempted to approve an `EXPECTATION_CHANGE` patch |
