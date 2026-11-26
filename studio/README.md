# Assay Studio (TypeScript / React SPA)

This directory hosts the **Assay Studio UI** (`TSD-MOD-01`), built with TypeScript and React (Vite) and embedded into the `assay` Go binary via `//go:embed`.

## Architecture Constraints

- **Loopback Proxy Security (`ADR-011`):** Studio never connects directly to `agent-browser`'s WebSocket port. Instead, it connects through Go's authenticated loopback proxy (`/ws/studio/stream`) with exact `Host` and `Origin` validation, `HttpOnly; SameSite=Strict` session cookies, single-use WS tickets, and 1:1 `pacing: ack` frame relay.
- **Schema-First Types (`ADR-002`):** Frontend data types are generated from or validated against [`../schemas/`](../schemas/) (`assay.test.v1.json`, `evidence.manifest.v1.json`, `roles.v1.json`).

*(Scheduled for Phase 1B once the core Go CLI runner and Studio WS gateway are in place.)*
