# Assay Enterprise Data Processing Addendum (DPA) Security Specification

Effective Scope: Assay OSS Runner (`v0.1.0`), Assay Team Cloud Control Plane, and Assay Enterprise VPC/Air-Gapped Deployments (`BRD §5`, `PRD-024`, `SRS-028`, `NFR-007`).

## 1. Data Residency & Regional Storage Pinning
- Regulated customers select either **United States (`us` / `us-east-1`)** or **European Union (`eu` / `eu-central-1`, `eu-west-1`)** at tenant onboarding (`PUT /api/v1/residency/policy`).
- `RegionalStorageRouter` enforces strict macro-region consistency and fails closed (`403 ASY-VPC-RESIDENCY`) on any cross-region storage bucket or region mismatch before presigned upload URLs are issued.
- Under Split-Plane VPC and Air-Gapped topologies (`SRS §8 Topology 4`), customer application binaries, DOM snapshots, and Vault credentials never leave the customer's private VPC.

## 2. Hosted & WORM Retention Controls (`TSD §6.2`)
- **Team Cloud Standard:** Automatic expiry and object prefix deletion after **90 days**.
- **Enterprise WORM Compliance:** Configurable **365 days (1 year) to 2,555 days (7 years)** WORM retention (`WORMLocked: true`), rejecting premature deletions with `403 ASY-VPC-WORM_LOCKED`.
- **Immutable Governance Trail:** PostgreSQL `audit_log` rows are guarded by a database `BEFORE UPDATE OR DELETE` trigger (`trg_audit_log_immutable`) alongside SHA-256 hash chaining verified via `assay cloud audit-verify`.

## 3. Zero-Training AI Guarantee & BYOK Isolation
- Assay sends zero customer credentials or unredacted HAR/screenshot data to model endpoints.
- Enterprise deployments can route all `ROLE-01`..`ROLE-07` inference traffic exclusively to customer-controlled private endpoints:
  - Self-hosted **`vLLM`** / **`Ollama`** inside the customer VPC (`http://...` / private ClusterIP),
  - **AWS Bedrock** VPC PrivateLink endpoints,
  - **Google Cloud Vertex AI** Private Service Connect (PSC),
  - **Azure OpenAI** private VNet endpoints (`type: "azure-openai"` with `vpcEndpoint`).
- When using BYOK (`$0`-markup pass-through in `AIGateway`), model provider terms govern data handling directly under the customer's enterprise agreement (zero model training retention).

## 4. Credential & Vault Sub-Processing Posture
- Out-of-process `agent-browser.plugin.v1` stdio plugins (`assay vault-plugin`) retrieve secrets from **HashiCorp Vault**, **AWS Secrets Manager**, or **1Password Connect** into volatile process RAM, inject them cleanly during test login, and zero memory buffers (`SecretMaterial.Wipe()`) with **zero disk persistence** and **zero LLM prompt inclusion**.
- Every uploaded Evidence Bundle is gated client-side and server-side on `manifest.redactionSummary.redactionVerified == true` (`422 ASY-SEC-REDACT` HTTP + Postgres `CHECK (redaction_verified = TRUE)`).

## 5. Sub-Processors & Hosting Boundaries (Selectable by Region)

| Category | Cloud Control Plane Option | VPC / Air-Gapped Option | Data Transited |
| :--- | :--- | :--- | :--- |
| Object Storage | Regional S3 or GCS (`us` or `eu` pinned) | Customer VPC S3-compatible / GCS bucket | Redacted Evidence Bundles only (`redactionVerified=true`) |
| Relational State | Regional Managed PostgreSQL | Customer-hosted PostgreSQL inside VPC | Tenant metadata, run verdicts, approvals, hash-chained audit logs |
| Identity Federation | Customer IdP (Okta / Entra ID via SAML 2.0 / OIDC / SCIM v2) | Customer IdP inside VPC/intranet | Group claims & signed assertions (no IdP passwords) |
| Model Inference | Customer BYOK or Managed Credits Gateway | Customer VPC `vLLM` / Bedrock VPC / Vertex PSC / Azure VNet | Nonce-wrapped scrubbed DOM/failure diffs (`UntrustedEvidence`) |

## 6. Security Incident Response & Continuous Verification
- **Continuous Canary Audit (`NFR-007`):** `assay cloud security-audit` validates zero secret canary leakage across HAR files, trace JSONL/logs, PNG secret masks, LLM prompts, OTLP HTTP/JSONL spans, and WORM audit logs before every release.
- **Incident Notification SLA:** Customers are notified within **24 hours** of any confirmed unauthorized disclosure affecting tenant-scoped artifacts or audit chains, accompanied by signed Release/Audit verification forensic outputs.
