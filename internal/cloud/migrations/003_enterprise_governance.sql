-- SRS §5 / SRS-026 / SRS-027 Enterprise Identity, RBAC, Immutable WORM Audit Log & Release Sign-Off Schema

CREATE TABLE IF NOT EXISTS sso_providers (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  protocol TEXT NOT NULL CHECK (protocol IN ('saml', 'oidc')),
  entity_id TEXT NOT NULL,
  config_json JSONB NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, protocol)
);

CREATE TABLE IF NOT EXISTS scim_users (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  scim_user_id TEXT NOT NULL,
  external_id TEXT NOT NULL DEFAULT '',
  user_name TEXT NOT NULL,
  display_name TEXT NOT NULL DEFAULT '',
  email TEXT NOT NULL DEFAULT '',
  active BOOLEAN NOT NULL DEFAULT TRUE,
  role TEXT NOT NULL DEFAULT 'viewer' CHECK (role IN ('viewer', 'author', 'lead', 'admin')),
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, scim_user_id),
  UNIQUE (tenant_id, user_name)
);

CREATE TABLE IF NOT EXISTS scim_groups (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  scim_group_id TEXT NOT NULL,
  display_name TEXT NOT NULL,
  mapped_role TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, scim_group_id)
);

CREATE TABLE IF NOT EXISTS scim_group_members (
  tenant_id TEXT NOT NULL,
  scim_group_id TEXT NOT NULL,
  scim_user_id TEXT NOT NULL,
  PRIMARY KEY (tenant_id, scim_group_id, scim_user_id)
);

-- SRS-027: Append-only tamper-evident hash-chained audit log.
CREATE TABLE IF NOT EXISTS audit_log (
  seq_num BIGINT PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  prev_hash TEXT NOT NULL,
  entry_hash TEXT NOT NULL UNIQUE,
  actor TEXT NOT NULL,
  actor_role TEXT NOT NULL,
  action TEXT NOT NULL,
  resource_type TEXT NOT NULL DEFAULT '',
  resource_id TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL,
  error_code TEXT NOT NULL DEFAULT '',
  metadata_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_audit_log_tenant_seq
  ON audit_log (tenant_id, seq_num DESC);

CREATE OR REPLACE FUNCTION assay_prevent_audit_mutation() RETURNS trigger AS $$
BEGIN
  RAISE EXCEPTION 'audit_log is append-only (SRS-027 WORM policy)';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_audit_log_immutable ON audit_log;
CREATE TRIGGER trg_audit_log_immutable
  BEFORE UPDATE OR DELETE ON audit_log
  FOR EACH ROW EXECUTE FUNCTION assay_prevent_audit_mutation();

-- PRD-023 / SRS-027: Cryptographically signed Release Sign-Off records.
CREATE TABLE IF NOT EXISTS release_signoffs (
  id BIGSERIAL PRIMARY KEY,
  tenant_id TEXT NOT NULL,
  signoff_id TEXT NOT NULL,
  release_tag TEXT NOT NULL,
  build_sha TEXT NOT NULL,
  signed_by_actor TEXT NOT NULL,
  signed_by_role TEXT NOT NULL,
  content_sha256 TEXT NOT NULL,
  signature_b64 TEXT NOT NULL,
  pack_json JSONB NOT NULL,
  generated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  UNIQUE (tenant_id, signoff_id)
);
