-- SRS §5 Control Plane Entity Schema (Topology 3 — Postgres + S3/GCS Hosted Evidence Store)
-- Strict tenant_id partitioning, ADR-006 redaction enforcement, and TSD §6.2 90-day retention tracking.

CREATE TABLE IF NOT EXISTS schema_migrations (
  version TEXT PRIMARY KEY,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS tenants (
  tenant_id TEXT PRIMARY KEY,
  name TEXT NOT NULL DEFAULT '',
  retention_days INTEGER NOT NULL DEFAULT 90 CHECK (retention_days > 0),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- SRS §5 SUITE entity
CREATE TABLE IF NOT EXISTS suites (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  suite_id TEXT NOT NULL,
  name TEXT NOT NULL,
  repo TEXT NOT NULL DEFAULT '',
  default_branch TEXT NOT NULL DEFAULT 'main',
  env TEXT NOT NULL DEFAULT 'staging',
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, suite_id)
);

-- SRS §5 TEST entity
CREATE TABLE IF NOT EXISTS tests (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  test_id TEXT NOT NULL,
  suite_id TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL,
  driver TEXT NOT NULL DEFAULT 'web',
  spec_path TEXT NOT NULL DEFAULT '',
  ac_refs_json JSONB NOT NULL DEFAULT '[]'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, test_id)
);

-- SRS §5 RUN entity
CREATE TABLE IF NOT EXISTS runs (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  run_id TEXT NOT NULL,
  suite_id TEXT NOT NULL DEFAULT '',
  test_id TEXT NOT NULL,
  spec_file TEXT NOT NULL DEFAULT '',
  env TEXT NOT NULL DEFAULT '',
  driver TEXT NOT NULL DEFAULT '',
  final_state TEXT NOT NULL,
  passed BOOLEAN NOT NULL,
  flaky_pass BOOLEAN NOT NULL DEFAULT FALSE,
  retries_used INTEGER NOT NULL DEFAULT 0,
  llm_calls INTEGER NOT NULL DEFAULT 0,
  llm_cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
  error_code TEXT NOT NULL DEFAULT '',
  duration_ms BIGINT NOT NULL DEFAULT 0,
  build_sha TEXT NOT NULL DEFAULT '',
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, run_id, test_id)
);

CREATE INDEX IF NOT EXISTS idx_runs_tenant_test_recorded
  ON runs (tenant_id, test_id, recorded_at DESC, id DESC);

-- SRS §5 EVIDENCE entity (SRS-013 hard gate: redaction_verified must be TRUE)
CREATE TABLE IF NOT EXISTS evidence_bundles (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  evidence_id TEXT NOT NULL,
  run_id TEXT NOT NULL,
  test_id TEXT NOT NULL,
  redaction_verified BOOLEAN NOT NULL CHECK (redaction_verified = TRUE),
  storage_provider TEXT NOT NULL,
  bucket TEXT NOT NULL,
  object_prefix TEXT NOT NULL,
  manifest_json JSONB NOT NULL,
  artifact_paths_json JSONB NOT NULL DEFAULT '[]'::jsonb,
  status TEXT NOT NULL DEFAULT 'PENDING_UPLOAD',
  retention_days INTEGER NOT NULL DEFAULT 90 CHECK (retention_days > 0),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  uploaded_at TIMESTAMPTZ,
  expires_at TIMESTAMPTZ NOT NULL,
  deleted_at TIMESTAMPTZ,
  UNIQUE (tenant_id, evidence_id),
  UNIQUE (tenant_id, run_id, test_id)
);

CREATE INDEX IF NOT EXISTS idx_evidence_tenant_expires
  ON evidence_bundles (tenant_id, expires_at)
  WHERE deleted_at IS NULL;

-- SRS §5 FLAKE_RECORD entity
CREATE TABLE IF NOT EXISTS flake_records (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  test_id TEXT NOT NULL,
  window_size INTEGER NOT NULL DEFAULT 20,
  total_runs INTEGER NOT NULL DEFAULT 0,
  flips INTEGER NOT NULL DEFAULT 0,
  flaky_passes INTEGER NOT NULL DEFAULT 0,
  consecutive_flaky_passes INTEGER NOT NULL DEFAULT 0,
  flake_score DOUBLE PRECISION NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'HEALTHY',
  quarantined BOOLEAN NOT NULL DEFAULT FALSE,
  history_json JSONB NOT NULL DEFAULT '[]'::jsonb,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, test_id)
);

CREATE INDEX IF NOT EXISTS idx_flake_tenant_quarantined
  ON flake_records (tenant_id, quarantined, flake_score DESC);

-- SRS §5 APPROVAL entity (ADR-007 two-tier RBAC)
CREATE TABLE IF NOT EXISTS approvals (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  approval_id TEXT NOT NULL,
  run_id TEXT NOT NULL,
  test_id TEXT NOT NULL,
  spec_file TEXT NOT NULL DEFAULT '',
  patch_type TEXT NOT NULL,
  requires_lead_approval BOOLEAN NOT NULL DEFAULT FALSE,
  status TEXT NOT NULL DEFAULT 'DRAFT',
  approved_by_role TEXT NOT NULL DEFAULT '',
  approved_by_actor TEXT NOT NULL DEFAULT '',
  audit_reason TEXT NOT NULL DEFAULT '',
  draft_json JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  decided_at TIMESTAMPTZ,
  UNIQUE (tenant_id, approval_id)
);

CREATE INDEX IF NOT EXISTS idx_approvals_tenant_status
  ON approvals (tenant_id, status, updated_at DESC);

-- SRS §5 ACCEPTANCE_CRITERION entity
CREATE TABLE IF NOT EXISTS acceptance_criteria (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  ac_id TEXT NOT NULL,
  suite_id TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL,
  source_ref TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'UNCOVERED',
  linked_test_ids_json JSONB NOT NULL DEFAULT '[]'::jsonb,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, ac_id)
);

CREATE INDEX IF NOT EXISTS idx_ac_tenant_suite
  ON acceptance_criteria (tenant_id, suite_id, status);

-- SRS §5 MODEL_INVOCATION entity (cost & governance ledger)
CREATE TABLE IF NOT EXISTS model_invocations (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  invocation_id TEXT NOT NULL,
  run_id TEXT NOT NULL DEFAULT '',
  test_id TEXT NOT NULL DEFAULT '',
  role_id TEXT NOT NULL,
  provider TEXT NOT NULL,
  model TEXT NOT NULL,
  tokens_in INTEGER NOT NULL DEFAULT 0,
  tokens_out INTEGER NOT NULL DEFAULT 0,
  cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
  latency_ms BIGINT NOT NULL DEFAULT 0,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, invocation_id)
);

CREATE INDEX IF NOT EXISTS idx_model_inv_tenant_run
  ON model_invocations (tenant_id, run_id, role_id);
