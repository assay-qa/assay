# SOC 2 Type II Control Mapping — Assay Enterprise Control Plane

This document maps Assay's technical controls across the SOC 2 Trust Services Criteria (Security `CC6`/`CC7`/`CC8`, Availability `A1`, Confidentiality `C1`) to enforced runtime code paths, canonical `ASY-*` error diagnostics, and automated verification commands.

## 1. Access Control & Identity Governance (`CC6.1`, `CC6.2`, `CC6.3`)

| SOC 2 Criteria | Assay Requirement | Implementation Modules | Enforcement & Error Codes | Automated Verification |
| :--- | :--- | :--- | :--- | :--- |
| **CC6.1** Logical Access Controls | 4-Role RBAC (`Viewer`, `Author`, `Lead`, `Admin`) + least-privilege CLI token scopes | `internal/cloud/rbac.go`, `internal/studio/auth.go`, `internal/studio/ws.go` | Fail-closed `403 ASY-AUTH-ROLE_DENIED`, `403 ASY-AUTH-SCOPE_DENIED`, `403 ASY-CLOUD-FORBIDDEN` | `go test -race ./internal/cloud/... ./internal/studio/...` |
| **CC6.2** User Registration & Termination | SAML 2.0 XML + OIDC ID token federation; SCIM v2 directory provisioning and instant deprovisioning revocation | `internal/cloud/sso.go`, `internal/cloud/scim.go` | Expired IdP X.509 cert rejects with `403 ASY-AUTH-CERT_EXPIRED`; invalid/expired assertions reject with `401 ASY-AUTH-SSO_INVALID` / `ASY-AUTH-ASSERTION_EXPIRED` | `TestSAMLAndOIDCAssertionsCertExpiryAndFailClosedRBAC`, `TestSCIMProvisioningGroupRoleMappingDeprovisionAndScopedCLITokens` |
| **CC6.3** Segregation of Duties | Two-Tier Human Approval Gate separating Author (`LOCATOR_UPDATE`) from QA Lead (`EXPECTATION_CHANGE`) | `internal/heal/heal.go`, `internal/cloud/escalation.go`, `internal/studio/api.go` | Body role spoofing clamped (`ClampRole`); non-Lead rejects with `403 ASY-AUTH-LEAD_REQ` + audit log event | `TestMandatoryLeadApprovalQueueAuditHashChainAndReleaseSignOff` |

## 2. Credential Protection & Zero-Leak Telemetry (`CC6.6`, `CC6.7`, `C1.1`)

| SOC 2 Criteria | Assay Requirement | Implementation Modules | Enforcement & Error Codes | Automated Verification |
| :--- | :--- | :--- | :--- | :--- |
| **CC6.6** Network Boundary Protection | Split-plane outbound-polling VPC agent (zero inbound ports) + `--allowed-domains` & K8s zero-egress `NetworkPolicy` | `internal/cloud/vpc_runner.go`, `internal/driver/policy.go`, `deploy/helm/assay-vpc-runner/` | Non-allowlisted outbound requests blocked pre-dial (`403 ASY-VPC-EGRESS_BLOCKED`) | `TestSplitPlaneVPCPollAgentAndAirGappedSmokeSuite` |
| **CC6.7** Secrets Never Stored in Plaintext | Out-of-process `agent-browser.plugin.v1` stdio Vault adapters (HashiCorp Vault, AWS Secrets Manager SigV4, 1Password Connect) | `internal/vault/protocol.go`, `hashicorp.go`, `aws_secrets.go`, `onepassword.go`, `internal/cli/vault.go` | Secrets live strictly in RAM (`SecretMaterial.Wipe()`); zero plaintext disk files written | `TestOutOfProcessVaultPluginsHandshakeAndZeroDiskWrites` |
| **C1.1** Confidentiality & Data Scrubbing | `NFR-007` automated canary scrubbing across HARs, traces, PNG secret boxes, LLM prompts, OTLP spans, and audit metadata | `internal/evidence/scrubber.go`, `internal/telemetry/telemetry.go`, `internal/security/canary_audit.go` | Unredacted cloud uploads rejected (`422 ASY-SEC-REDACT`); DB constraint `CHECK (redaction_verified = TRUE)` | `assay cloud security-audit --json` (`TestNFR007ZeroLeakCanarySecurityAudit`) |

## 3. Audit Logging, Change Management & Retention (`CC7.2`, `CC8.1`, `A1.2`)

| SOC 2 Criteria | Assay Requirement | Implementation Modules | Enforcement & Error Codes | Automated Verification |
| :--- | :--- | :--- | :--- | :--- |
| **CC7.2** System Monitoring & Tamper-Evident Audit | Append-only SHA-256 hash-chained Audit Log + PostgreSQL WORM trigger + strict compliance fail-closed sink | `internal/cloud/audit.go`, `internal/cloud/migrations/003_enterprise_governance.sql` | Strict compliance outage halts mutations (`503 ASY-AUD-001`) without state corruption | `assay cloud audit-verify`, `TestStrictComplianceAuditOutageFailsClosedWithASYAUD001` |
| **CC8.1** Release Change Authorization | Cryptographically signed (Ed25519 + SHA-256) Release Sign-Off Packs (JSON + PDF) linked to build SHA and AC matrix | `internal/cloud/signoff.go`, `internal/cli/cloud.go` | Non-Lead exports blocked (`403 ASY-AUTH-ROLE_DENIED`); offline `--verify` detects tampering | `assay cloud signoff --verify <pack.json>` |
| **A1.2** Data Residency & WORM Retention | EU/US macro-region storage pinning and immutable `365d–2555d` (1–7 year) WORM retention locks | `internal/cloud/residency.go`, `internal/cloud/artifacts.go` | Cross-region routing rejected (`403 ASY-VPC-RESIDENCY`); premature deletion blocked (`403 ASY-VPC-WORM_LOCKED`) | `TestEUResidencyPinningWORMRetentionLockAndEarlyDeleteBlock` |
