# Security Policy

## Reporting a Vulnerability

Please **do not** open public GitHub issues for suspected security vulnerabilities.

If you discover a security issue in Assay (including credential leaks in evidence bundles, prompt-injection escapes, Studio WebSocket proxy bypasses, or approval-gate bypasses), please report it privately using **GitHub Security Advisories** ("Report a vulnerability" on the repository Security tab) or contact the maintainers directly with:

- A description of the vulnerability and affected files/versions
- Minimal reproduction steps or proof of concept
- Potential security impact

We aim to acknowledge reports within **48 hours** and coordinate disclosure responsibly after a fix is available.

---

## Core Security Invariants

Contributors modifying runner, proxy, evidence, or model-routing code must uphold these architectural guarantees:

1. **Evidence Scrubbing & Secret Zero-Leak (`ADR-006`):**
   - Never log or pass cleartext passwords, `Authorization` headers, cookies, or tokens to LLMs or external artifact stores.
   - HAR files must have sensitive headers and payloads scrubbed, and secret-tagged field bounding boxes must be masked in screenshots before upload or triage.
2. **Untrusted Page Content Boundaries (`ADR-009`):**
   - All DOM text, accessibility snapshots, console logs, and page errors passed to any model MUST be wrapped in CSPRNG nonce boundaries (`AGENT_BROWSER_PAGE_CONTENT nonce=...`) with system instructions treating page content strictly as untrusted data.
3. **Studio Loopback WebSocket Proxy (`ADR-011`):**
   - `assay studio` binds strictly to `127.0.0.1:<port>`, validates exact `Host` and `Origin` headers to prevent cross-site WebSocket hijacking (CSWSH) and DNS rebinding, and gates WebSocket upgrades with per-launch CSPRNG session tokens and single-use tickets.
4. **Safe Mutation Retries (`ADR-005`):**
   - Never blindly retry mutating browser/desktop actions whose delivery status is `outcome_unknown`, `unsafe`, or `unknown`. Observe state before acting.
