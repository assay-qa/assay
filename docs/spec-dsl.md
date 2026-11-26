# Assay Test Spec DSL (`assay.test.v1`) & Error Taxonomy

## Schema Contract

Every test file is a Git-versioned JSON document validated against [`../schemas/assay.test.v1.json`](../schemas/assay.test.v1.json):

- `schemaVersion`: Must be `"assay.test.v1"`.
- `driver`: `"web"`, `"desktop"`, or `"hybrid-electron"`.
- `steps[]`: Non-empty list of steps with unique IDs and mandatory plain-English `intent`.
- `target`: Multi-signal locator chain (`primary` + ordered `fallbacks[]`) using `testid`, `role`, `label`, `placeholder`, `native_id`, `desktop_role_name`, `hint`, `css`, `xpath`, or `text`.
- `assertions[]`:
  - `mode: "hard"`: Evaluated strictly in Go against driver state (`$0` LLM cost). Any Hard failure fails the test immediately.
  - `mode: "soft"`: Evaluated via `ROLE-03` (Visual) or `ROLE-04` (Text/AX) only when all Hard assertions on that step pass. Default confidence threshold is `0.80`; `< 0.80` or `INCONCLUSIVE` transitions to `NEEDS_REVIEW`, never silent `PASS`.

See [`../examples/web-checkout-promo.assay.json`](../examples/web-checkout-promo.assay.json) and [`../examples/hybrid-electron-export.assay.json`](../examples/hybrid-electron-export.assay.json).

---

## CLI Exit Codes

| Exit Code | Meaning |
|---|---|
| `0` | All active tests/checks passed |
| `1` | One or more tests failed (`PRODUCT_BUG`, `UI_DRIFT`, or assertion failure) |
| `2` | Configuration, schema validation (`ASY-SCHEMA-001`), permission, or infrastructure error |
| `3` | Only `QUARANTINED` tests failed (when `--allow-quarantined-pass` is set) |

---

## Canonical Error Codes (`ASY-*`)

| Code | Category | Meaning |
|---|---|---|
| `ASY-SCHEMA-001` | Config / DSL | Invalid `assay.test.v1` or `assay.config.json` |
| `ASY-DRV-TIMEOUT` | Driver | Exceeded step or wait budget (`page_wedged` / `TIMEOUT`) |
| `ASY-RUN-LOCATOR` | Replay | All fallback locators failed or element is covered (`covered by ...`) |
| `ASY-DRV-POLICY` | Policy | `POLICY_DENIED` (`requiresHeaded: true` missing) or blocked action verb |
| `ASY-SEC-REDACT` | Security | Evidence scrubber failed to parse HAR or mask secret bounding box |
| `ASY-MOD-SCHEMA` | Model SPI | Model returned malformed JSON or omitted `citedEvidenceIds` |
| `ASY-COST-CAP` | Budget | Per-run token or USD ceiling reached |
| `ASY-AUTH-LEAD_REQ` | Approval Gate | Non-Lead attempted to approve an `EXPECTATION_CHANGE` patch |
