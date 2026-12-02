# Assay Studio (TypeScript / React SPA)

This directory hosts the **Assay Studio UI** (`TSD-MOD-01`), built with TypeScript, React, and Vite and embedded into the static `assay` Go binary via `//go:embed` (`ADR-002`).

## Architecture Constraints

- **Loopback Proxy Security (`ADR-011`):** Studio connects through Go's authenticated loopback proxy (`/ws/studio/stream`) with exact `Host` and `Origin` validation, `HttpOnly; SameSite=Strict` session cookies, single-use WebSocket tickets, and 1:1 `pacing: ack` frame relay.
- **Schema-First Types (`ADR-002`):** Frontend types (`src/types/assay.ts`) and validation (`src/lib/validateSpec.ts`) mirror [`../schemas/`](../schemas/) (`assay.test.v1.json`, `evidence.manifest.v1.json`, `roles.v1.json`).
- **Screens Implemented:**
  - `SCR-01` (`WorkspaceView`): Plain-English Intent / JSON dual editor, AC tagging, live WebSocket viewport, out-of-band step recorder, and Hard (`$0`) vs badged Soft (AI) assertion picker.
  - `SCR-03` (`EvidenceTriageView`): Evidence-first scrubbed video/screenshot/diff/console/HAR viewer paired with `ROLE-05` triage citations and `PRODUCT_BUG` heal blocking.
  - `SCR-04` (`HealDiffModal`): Before/after target preview, RFC 6902 diff view, `EXPECTATION_CHANGE` QA Lead lock (`ASY-AUTH-LEAD_REQ`), and mandatory Dry-Run Replay commit.

## Development & Build

```bash
# Install dependencies and run tests/build
cd studio
npm ci
npm run typecheck
npm test
npm run build

# Build the Go binary with embedded Studio assets (from repo root)
make build-studio
```
