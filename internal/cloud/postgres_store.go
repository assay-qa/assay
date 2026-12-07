package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/triage"
)

// PostgresStore persists SRS §5 Control Plane entities in PostgreSQL partitioned by tenant_id
// using the `psql` CLI (pure Go stdlib, zero third-party database driver dependencies).
type PostgresStore struct {
	dsn     string
	psqlBin string
	window  int
}

// NewPostgresStore constructs a PostgresStore targeting dsn (requires `psql` on PATH).
func NewPostgresStore(dsn string, window int) (*PostgresStore, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, fmt.Errorf("postgres DSN cannot be empty")
	}
	psqlBin, err := exec.LookPath("psql")
	if err != nil {
		return nil, fmt.Errorf("psql CLI is required for PostgreSQL store: %w", err)
	}
	if window <= 1 {
		window = triage.DefaultFlakeWindow
	}
	return &PostgresStore{
		dsn:     trimmed,
		psqlBin: psqlBin,
		window:  window,
	}, nil
}

// ApplyMigrations executes embedded PostgreSQL migrations inside migrations/*.sql idempotently.
func (p *PostgresStore) ApplyMigrations(ctx context.Context) ([]string, error) {
	files, err := MigrationFiles()
	if err != nil {
		return nil, err
	}
	var applied []string
	for _, name := range files {
		sqlBody, readErr := MigrationSQL(name)
		if readErr != nil {
			return applied, readErr
		}
		if execErr := p.execSQL(ctx, sqlBody); execErr != nil {
			return applied, fmt.Errorf("apply migration %s: %w", name, execErr)
		}
		recSQL := fmt.Sprintf(`INSERT INTO schema_migrations (version) VALUES (%s) ON CONFLICT (version) DO NOTHING;`, pgQuote(name))
		if execErr := p.execSQL(ctx, recSQL); execErr != nil {
			return applied, fmt.Errorf("record migration %s: %w", name, execErr)
		}
		applied = append(applied, name)
	}
	return applied, nil
}

// UpsertSuite inserts or updates a SUITE row partitioned by tenant_id.
func (p *PostgresStore) UpsertSuite(ctx context.Context, suite SuiteRecord) (SuiteRecord, error) {
	if strings.TrimSpace(suite.TenantID) == "" {
		return SuiteRecord{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if strings.TrimSpace(suite.SuiteID) == "" || strings.TrimSpace(suite.Name) == "" {
		return SuiteRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "suiteId and name are required"}
	}
	now := time.Now().UTC()
	if suite.CreatedAt.IsZero() {
		suite.CreatedAt = now
	}
	if suite.UpdatedAt.IsZero() {
		suite.UpdatedAt = now
	}
	q := fmt.Sprintf(`
INSERT INTO suites (tenant_id, suite_id, name, repo, default_branch, env, created_at, updated_at)
VALUES (%s, %s, %s, %s, %s, %s, %s, %s)
ON CONFLICT (tenant_id, suite_id) DO UPDATE SET
  name = EXCLUDED.name,
  repo = EXCLUDED.repo,
  default_branch = EXCLUDED.default_branch,
  env = EXCLUDED.env,
  updated_at = EXCLUDED.updated_at;`,
		pgQuote(suite.TenantID), pgQuote(suite.SuiteID), pgQuote(suite.Name),
		pgQuote(suite.Repo), pgQuote(suite.DefaultBranch), pgQuote(suite.Env),
		pgQuote(suite.CreatedAt.UTC().Format(time.RFC3339Nano)),
		pgQuote(suite.UpdatedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return SuiteRecord{}, err
	}
	return suite, nil
}

// ListSuites returns SUITE rows scoped strictly to tenantID.
func (p *PostgresStore) ListSuites(ctx context.Context, tenantID string) ([]SuiteRecord, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", suite_id AS "suiteId", name, repo, default_branch AS "defaultBranch", env, created_at AS "createdAt", updated_at AS "updatedAt" FROM suites WHERE tenant_id = %s ORDER BY suite_id ASC) t;`, pgQuote(tenantID))
	var out []SuiteRecord
	if err := p.queryJSON(ctx, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertTest inserts or updates a TEST row partitioned by tenant_id.
func (p *PostgresStore) UpsertTest(ctx context.Context, test TestRecord) (TestRecord, error) {
	if strings.TrimSpace(test.TenantID) == "" {
		return TestRecord{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if strings.TrimSpace(test.TestID) == "" || strings.TrimSpace(test.Title) == "" {
		return TestRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "testId and title are required"}
	}
	now := time.Now().UTC()
	if test.CreatedAt.IsZero() {
		test.CreatedAt = now
	}
	if test.UpdatedAt.IsZero() {
		test.UpdatedAt = now
	}
	acJSON, _ := json.Marshal(test.ACRefs)
	q := fmt.Sprintf(`
INSERT INTO tests (tenant_id, test_id, suite_id, title, driver, spec_path, ac_refs_json, created_at, updated_at)
VALUES (%s, %s, %s, %s, %s, %s, %s::jsonb, %s, %s)
ON CONFLICT (tenant_id, test_id) DO UPDATE SET
  suite_id = EXCLUDED.suite_id,
  title = EXCLUDED.title,
  driver = EXCLUDED.driver,
  spec_path = EXCLUDED.spec_path,
  ac_refs_json = EXCLUDED.ac_refs_json,
  updated_at = EXCLUDED.updated_at;`,
		pgQuote(test.TenantID), pgQuote(test.TestID), pgQuote(test.SuiteID),
		pgQuote(test.Title), pgQuote(test.Driver), pgQuote(test.SpecPath),
		pgQuote(string(acJSON)),
		pgQuote(test.CreatedAt.UTC().Format(time.RFC3339Nano)),
		pgQuote(test.UpdatedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return TestRecord{}, err
	}
	return test, nil
}

// ListTests returns TEST rows scoped strictly to tenantID.
func (p *PostgresStore) ListTests(ctx context.Context, tenantID, suiteID string) ([]TestRecord, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	where := fmt.Sprintf(`tenant_id = %s`, pgQuote(tenantID))
	if s := strings.TrimSpace(suiteID); s != "" {
		where += fmt.Sprintf(` AND suite_id = %s`, pgQuote(s))
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", test_id AS "testId", suite_id AS "suiteId", title, driver, spec_path AS "specPath", ac_refs_json AS "acRefs", created_at AS "createdAt", updated_at AS "updatedAt" FROM tests WHERE %s ORDER BY test_id ASC) t;`, where)
	var out []TestRecord
	if err := p.queryJSON(ctx, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RecordRun appends a RUN row and updates the tenant's rolling FLAKE_RECORD in PostgreSQL.
func (p *PostgresStore) RecordRun(ctx context.Context, run RunRecord) (RunRecord, FlakeRecordEntry, error) {
	if strings.TrimSpace(run.TenantID) == "" {
		return RunRecord{}, FlakeRecordEntry{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if strings.TrimSpace(run.RunID) == "" || strings.TrimSpace(run.TestID) == "" {
		return RunRecord{}, FlakeRecordEntry{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "runId and testId are required"}
	}
	if run.RecordedAt.IsZero() {
		run.RecordedAt = time.Now().UTC()
	}

	q := fmt.Sprintf(`
INSERT INTO runs (
  tenant_id, run_id, suite_id, test_id, spec_file, env, driver,
  final_state, passed, flaky_pass, retries_used, llm_calls, llm_cost_usd,
  error_code, duration_ms, build_sha, recorded_at
) VALUES (
  %s, %s, %s, %s, %s, %s, %s,
  %s, %t, %t, %d, %d, %s,
  %s, %d, %s, %s
) ON CONFLICT (tenant_id, run_id, test_id) DO NOTHING;`,
		pgQuote(run.TenantID), pgQuote(run.RunID), pgQuote(run.SuiteID), pgQuote(run.TestID),
		pgQuote(run.SpecFile), pgQuote(run.Env), pgQuote(run.Driver), pgQuote(run.FinalState),
		run.Passed, run.FlakyPass, run.RetriesUsed, run.LLMCalls,
		strconv.FormatFloat(run.LLMCostUSD, 'f', 6, 64),
		pgQuote(run.ErrorCode), run.DurationMS, pgQuote(run.BuildSHA),
		pgQuote(run.RecordedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return RunRecord{}, FlakeRecordEntry{}, err
	}

	recentRuns, err := p.ListRuns(ctx, run.TenantID, run.TestID, p.window)
	if err != nil {
		return RunRecord{}, FlakeRecordEntry{}, err
	}
	history := make([]triage.RunObservation, 0, len(recentRuns))
	for i := len(recentRuns) - 1; i >= 0; i-- {
		rr := recentRuns[i]
		history = append(history, triage.RunObservation{
			RunID:       rr.RunID,
			TestID:      rr.TestID,
			Passed:      rr.Passed,
			FlakyPass:   rr.FlakyPass,
			RetriesUsed: rr.RetriesUsed,
			ErrorCode:   rr.ErrorCode,
			DurationMS:  rr.DurationMS,
			RecordedAt:  rr.RecordedAt,
		})
	}
	flips, flakyPasses := 0, 0
	for i, item := range history {
		if i > 0 && item.Passed != history[i-1].Passed {
			flips++
		}
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			flakyPasses++
		}
	}
	consecutiveFlaky := 0
	for i := len(history) - 1; i >= 0; i-- {
		item := history[i]
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			consecutiveFlaky++
		} else {
			break
		}
	}
	score := triage.ComputeFlakeScore(flips, flakyPasses, p.window)
	status := triage.ClassifyFlakeStatus(score, consecutiveFlaky)
	now := time.Now().UTC()
	entry := FlakeRecordEntry{
		TenantID: run.TenantID,
		FlakeRecord: triage.FlakeRecord{
			TestID:                 run.TestID,
			WindowSize:             p.window,
			TotalRuns:              len(history),
			Flips:                  flips,
			FlakyPasses:            flakyPasses,
			ConsecutiveFlakyPasses: consecutiveFlaky,
			FlakeScore:             score,
			Status:                 status,
			Quarantined:            status == triage.StatusQuarantined,
			UpdatedAt:              now,
			History:                history,
		},
	}

	histJSON, _ := json.Marshal(history)
	fq := fmt.Sprintf(`
INSERT INTO flake_records (
  tenant_id, test_id, window_size, total_runs, flips, flaky_passes,
  consecutive_flaky_passes, flake_score, status, quarantined, history_json, updated_at
) VALUES (
  %s, %s, %d, %d, %d, %d,
  %d, %s, %s, %t, %s::jsonb, %s
) ON CONFLICT (tenant_id, test_id) DO UPDATE SET
  window_size = EXCLUDED.window_size,
  total_runs = EXCLUDED.total_runs,
  flips = EXCLUDED.flips,
  flaky_passes = EXCLUDED.flaky_passes,
  consecutive_flaky_passes = EXCLUDED.consecutive_flaky_passes,
  flake_score = EXCLUDED.flake_score,
  status = EXCLUDED.status,
  quarantined = EXCLUDED.quarantined,
  history_json = EXCLUDED.history_json,
  updated_at = EXCLUDED.updated_at;`,
		pgQuote(run.TenantID), pgQuote(run.TestID), entry.WindowSize, entry.TotalRuns, entry.Flips, entry.FlakyPasses,
		entry.ConsecutiveFlakyPasses, strconv.FormatFloat(entry.FlakeScore, 'f', 4, 64),
		pgQuote(string(entry.Status)), entry.Quarantined, pgQuote(string(histJSON)),
		pgQuote(now.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, fq); err != nil {
		return RunRecord{}, FlakeRecordEntry{}, err
	}
	return run, entry, nil
}

// ListRuns returns RUN rows scoped strictly to tenantID.
func (p *PostgresStore) ListRuns(ctx context.Context, tenantID, testID string, limit int) ([]RunRecord, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if limit <= 0 {
		limit = 100
	}
	where := fmt.Sprintf(`tenant_id = %s`, pgQuote(tenantID))
	if t := strings.TrimSpace(testID); t != "" {
		where += fmt.Sprintf(` AND test_id = %s`, pgQuote(t))
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", run_id AS "runId", suite_id AS "suiteId", test_id AS "testId", spec_file AS "specFile", env, driver, final_state AS "finalState", passed, flaky_pass AS "flakyPass", retries_used AS "retriesUsed", llm_calls AS "llmCalls", llm_cost_usd AS "llmCostUsd", error_code AS "errorCode", duration_ms AS "durationMs", build_sha AS "buildSha", recorded_at AS "recordedAt" FROM runs WHERE %s ORDER BY recorded_at DESC, id DESC LIMIT %d) t;`, where, limit)
	var out []RunRecord
	if err := p.queryJSON(ctx, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListFlakeRecords returns FLAKE_RECORD rows scoped strictly to tenantID.
func (p *PostgresStore) ListFlakeRecords(ctx context.Context, tenantID string) ([]FlakeRecordEntry, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", test_id AS "testId", window_size AS "windowSize", total_runs AS "totalRuns", flips, flaky_passes AS "flakyPasses", consecutive_flaky_passes AS "consecutiveFlakyPasses", flake_score AS "flakeScore", status, quarantined, history_json AS "history", updated_at AS "updatedAt" FROM flake_records WHERE tenant_id = %s ORDER BY test_id ASC) t;`, pgQuote(tenantID))
	var out []FlakeRecordEntry
	if err := p.queryJSON(ctx, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// PutEvidence admits a verified Evidence Bundle strictly enforcing SRS-013 redactionVerified == true.
func (p *PostgresStore) PutEvidence(ctx context.Context, rec EvidenceRecord) (EvidenceRecord, error) {
	if !rec.RedactionVerified || !rec.Manifest.RedactionSummary.RedactionVerified {
		return EvidenceRecord{}, &CloudError{
			Code:       ErrCodeRedactionRequired,
			HTTPStatus: http.StatusUnprocessableEntity,
			Message:    "refusing unredacted Evidence Bundle: redactionVerified=true is required (SRS-013)",
		}
	}
	if strings.TrimSpace(rec.TenantID) == "" {
		return EvidenceRecord{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.RetentionDays <= 0 {
		rec.RetentionDays = DefaultHostedRetentionDays
	}
	if rec.ExpiresAt.IsZero() {
		rec.ExpiresAt = rec.CreatedAt.Add(time.Duration(rec.RetentionDays) * 24 * time.Hour)
	}
	if rec.Status == "" {
		rec.Status = "PENDING_UPLOAD"
	}
	manifestJSON, _ := json.Marshal(rec.Manifest)
	pathsJSON, _ := json.Marshal(rec.ArtifactPaths)
	q := fmt.Sprintf(`
INSERT INTO evidence_bundles (
  tenant_id, evidence_id, run_id, test_id, redaction_verified,
  storage_provider, bucket, object_prefix, manifest_json, artifact_paths_json,
  status, retention_days, created_at, expires_at
) VALUES (
  %s, %s, %s, %s, %t,
  %s, %s, %s, %s::jsonb, %s::jsonb,
  %s, %d, %s, %s
) ON CONFLICT (tenant_id, evidence_id) DO UPDATE SET
  redaction_verified = EXCLUDED.redaction_verified,
  manifest_json = EXCLUDED.manifest_json,
  artifact_paths_json = EXCLUDED.artifact_paths_json,
  status = EXCLUDED.status,
  expires_at = EXCLUDED.expires_at,
  deleted_at = NULL;`,
		pgQuote(rec.TenantID), pgQuote(rec.EvidenceID), pgQuote(rec.RunID), pgQuote(rec.TestID), true,
		pgQuote(rec.StorageProvider), pgQuote(rec.Bucket), pgQuote(rec.ObjectPrefix),
		pgQuote(string(manifestJSON)), pgQuote(string(pathsJSON)),
		pgQuote(rec.Status), rec.RetentionDays,
		pgQuote(rec.CreatedAt.UTC().Format(time.RFC3339Nano)),
		pgQuote(rec.ExpiresAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return EvidenceRecord{}, err
	}
	return rec, nil
}

// CompleteEvidence marks an evidence bundle AVAILABLE in PostgreSQL.
func (p *PostgresStore) CompleteEvidence(ctx context.Context, tenantID, evidenceID string, uploadedAt time.Time) (EvidenceRecord, error) {
	if uploadedAt.IsZero() {
		uploadedAt = time.Now().UTC()
	}
	q := fmt.Sprintf(`UPDATE evidence_bundles SET status = 'AVAILABLE', uploaded_at = %s WHERE tenant_id = %s AND evidence_id = %s AND deleted_at IS NULL;`,
		pgQuote(uploadedAt.UTC().Format(time.RFC3339Nano)), pgQuote(tenantID), pgQuote(evidenceID))
	if err := p.execSQL(ctx, q); err != nil {
		return EvidenceRecord{}, err
	}
	rec, ok, err := p.GetEvidence(ctx, tenantID, evidenceID)
	if err != nil {
		return EvidenceRecord{}, err
	}
	if !ok {
		return EvidenceRecord{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("evidence %q not found for tenant", evidenceID)}
	}
	return rec, nil
}

// GetEvidence retrieves one active Evidence Bundle scoped to tenantID.
func (p *PostgresStore) GetEvidence(ctx context.Context, tenantID, evidenceID string) (EvidenceRecord, bool, error) {
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", evidence_id AS "evidenceId", run_id AS "runId", test_id AS "testId", redaction_verified AS "redactionVerified", storage_provider AS "storageProvider", bucket, object_prefix AS "objectPrefix", manifest_json AS "manifest", artifact_paths_json AS "artifactPaths", status, retention_days AS "retentionDays", created_at AS "createdAt", uploaded_at AS "uploadedAt", expires_at AS "expiresAt", deleted_at AS "deletedAt" FROM evidence_bundles WHERE tenant_id = %s AND evidence_id = %s AND deleted_at IS NULL LIMIT 1) t;`, pgQuote(tenantID), pgQuote(evidenceID))
	var rows []EvidenceRecord
	if err := p.queryJSON(ctx, q, &rows); err != nil {
		return EvidenceRecord{}, false, err
	}
	if len(rows) == 0 {
		return EvidenceRecord{}, false, nil
	}
	return rows[0], true, nil
}

// ListEvidence lists active Evidence Bundles scoped strictly to tenantID.
func (p *PostgresStore) ListEvidence(ctx context.Context, tenantID, runID string) ([]EvidenceRecord, error) {
	where := fmt.Sprintf(`tenant_id = %s AND deleted_at IS NULL`, pgQuote(tenantID))
	if r := strings.TrimSpace(runID); r != "" {
		where += fmt.Sprintf(` AND run_id = %s`, pgQuote(r))
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", evidence_id AS "evidenceId", run_id AS "runId", test_id AS "testId", redaction_verified AS "redactionVerified", storage_provider AS "storageProvider", bucket, object_prefix AS "objectPrefix", manifest_json AS "manifest", artifact_paths_json AS "artifactPaths", status, retention_days AS "retentionDays", created_at AS "createdAt", uploaded_at AS "uploadedAt", expires_at AS "expiresAt", deleted_at AS "deletedAt" FROM evidence_bundles WHERE %s ORDER BY created_at DESC) t;`, where)
	var rows []EvidenceRecord
	if err := p.queryJSON(ctx, q, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// PurgeExpiredEvidence soft-deletes expired 90-day Evidence Bundles and returns them for object storage cleanup.
func (p *PostgresStore) PurgeExpiredEvidence(ctx context.Context, now time.Time) ([]EvidenceRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := pgQuote(now.UTC().Format(time.RFC3339Nano))
	q := fmt.Sprintf(`
WITH purged AS (
  UPDATE evidence_bundles
  SET status = 'DELETED', deleted_at = %s
  WHERE deleted_at IS NULL AND expires_at <= %s
  RETURNING tenant_id AS "tenantId", evidence_id AS "evidenceId", run_id AS "runId", test_id AS "testId",
            redaction_verified AS "redactionVerified", storage_provider AS "storageProvider", bucket,
            object_prefix AS "objectPrefix", manifest_json AS "manifest", artifact_paths_json AS "artifactPaths",
            status, retention_days AS "retentionDays", created_at AS "createdAt", uploaded_at AS "uploadedAt",
            expires_at AS "expiresAt", deleted_at AS "deletedAt"
)
SELECT COALESCE(json_agg(purged), '[]'::json) FROM purged;`, ts, ts)
	var out []EvidenceRecord
	if err := p.queryJSON(ctx, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// UpsertApproval inserts or updates a tenant-scoped APPROVAL record in PostgreSQL.
func (p *PostgresStore) UpsertApproval(ctx context.Context, rec ApprovalRecord) (ApprovalRecord, error) {
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
	}
	if rec.Status == "" {
		rec.Status = heal.StatusDraft
	}
	draftJSON, _ := json.Marshal(rec.Draft)
	q := fmt.Sprintf(`
INSERT INTO approvals (
  tenant_id, approval_id, run_id, test_id, spec_file, patch_type,
  requires_lead_approval, status, approved_by_role, approved_by_actor,
  audit_reason, draft_json, created_at, updated_at
) VALUES (
  %s, %s, %s, %s, %s, %s,
  %t, %s, %s, %s,
  %s, %s::jsonb, %s, %s
) ON CONFLICT (tenant_id, approval_id) DO UPDATE SET
  patch_type = EXCLUDED.patch_type,
  requires_lead_approval = EXCLUDED.requires_lead_approval,
  status = EXCLUDED.status,
  approved_by_role = EXCLUDED.approved_by_role,
  approved_by_actor = EXCLUDED.approved_by_actor,
  audit_reason = EXCLUDED.audit_reason,
  draft_json = EXCLUDED.draft_json,
  updated_at = EXCLUDED.updated_at;`,
		pgQuote(rec.TenantID), pgQuote(rec.ApprovalID), pgQuote(rec.RunID), pgQuote(rec.TestID),
		pgQuote(rec.SpecFile), pgQuote(string(rec.PatchType)), rec.RequiresLeadApproval,
		pgQuote(rec.Status), pgQuote(rec.ApprovedByRole), pgQuote(rec.ApprovedByActor),
		pgQuote(rec.AuditReason), pgQuote(string(draftJSON)),
		pgQuote(rec.CreatedAt.UTC().Format(time.RFC3339Nano)),
		pgQuote(rec.UpdatedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return ApprovalRecord{}, err
	}
	return rec, nil
}

// ListApprovals lists APPROVAL records scoped strictly to tenantID.
func (p *PostgresStore) ListApprovals(ctx context.Context, tenantID, status string) ([]ApprovalRecord, error) {
	where := fmt.Sprintf(`tenant_id = %s`, pgQuote(tenantID))
	if st := strings.ToUpper(strings.TrimSpace(status)); st != "" {
		where += fmt.Sprintf(` AND UPPER(status) = %s`, pgQuote(st))
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", approval_id AS "approvalId", run_id AS "runId", test_id AS "testId", spec_file AS "specFile", patch_type AS "patchType", requires_lead_approval AS "requiresLeadApproval", status, approved_by_role AS "approvedByRole", approved_by_actor AS "approvedByActor", audit_reason AS "auditReason", draft_json AS "draft", created_at AS "createdAt", updated_at AS "updatedAt", decided_at AS "decidedAt" FROM approvals WHERE %s ORDER BY approval_id ASC) t;`, where)
	var rows []ApprovalRecord
	if err := p.queryJSON(ctx, q, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// DecideApproval enforces ADR-007 RBAC and persists decision state in PostgreSQL.
func (p *PostgresStore) DecideApproval(ctx context.Context, tenantID, approvalID, decision, role, actor, comment string, now time.Time) (ApprovalRecord, error) {
	existing, err := p.ListApprovals(ctx, tenantID, "")
	if err != nil {
		return ApprovalRecord{}, err
	}
	var target *ApprovalRecord
	for i := range existing {
		if existing[i].ApprovalID == approvalID {
			target = &existing[i]
			break
		}
	}
	if target == nil {
		return ApprovalRecord{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("approval %q not found for tenant", approvalID)}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rec := *target
	switch strings.ToUpper(strings.TrimSpace(decision)) {
	case "REJECT":
		rec.Status = heal.StatusRejected
		rec.ApprovedByRole = strings.ToLower(strings.TrimSpace(role))
		rec.ApprovedByActor = strings.TrimSpace(actor)
		rec.AuditReason = strings.TrimSpace(comment)
	case "APPROVE":
		risk := heal.RiskAssessment{
			EffectivePatchType:   rec.PatchType,
			RequiresLeadApproval: rec.RequiresLeadApproval || rec.PatchType == heal.PatchExpectationChange,
			RequiredRole:         heal.RequiredApprover(rec.PatchType),
		}
		eval := heal.EvaluateApproval(role, risk, comment)
		if !eval.Approved {
			return ApprovalRecord{}, &CloudError{Code: eval.ErrorCode, HTTPStatus: eval.HTTPStatus, Message: eval.Reason}
		}
		rec.Status = heal.StatusApplied
		rec.ApprovedByRole = eval.ApprovedByRole
		rec.ApprovedByActor = strings.TrimSpace(actor)
		rec.AuditReason = eval.AuditReason
		rec.Draft.Approval = &eval
		rec.Draft.Status = heal.StatusApplied
	default:
		return ApprovalRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "decision must be APPROVE or REJECT"}
	}
	rec.UpdatedAt = now
	rec.DecidedAt = &now
	return p.UpsertApproval(ctx, rec)
}

// UpsertAcceptanceCriterion persists a tenant-scoped ACCEPTANCE_CRITERION row in PostgreSQL.
func (p *PostgresStore) UpsertAcceptanceCriterion(ctx context.Context, ac AcceptanceCriterionRecord) (AcceptanceCriterionRecord, error) {
	if ac.UpdatedAt.IsZero() {
		ac.UpdatedAt = time.Now().UTC()
	}
	linkedJSON, _ := json.Marshal(ac.LinkedTestIDs)
	q := fmt.Sprintf(`
INSERT INTO acceptance_criteria (tenant_id, ac_id, suite_id, title, source_ref, status, linked_test_ids_json, updated_at)
VALUES (%s, %s, %s, %s, %s, %s, %s::jsonb, %s)
ON CONFLICT (tenant_id, ac_id) DO UPDATE SET
  suite_id = EXCLUDED.suite_id,
  title = EXCLUDED.title,
  source_ref = EXCLUDED.source_ref,
  status = EXCLUDED.status,
  linked_test_ids_json = EXCLUDED.linked_test_ids_json,
  updated_at = EXCLUDED.updated_at;`,
		pgQuote(ac.TenantID), pgQuote(ac.ACID), pgQuote(ac.SuiteID), pgQuote(ac.Title),
		pgQuote(ac.SourceRef), pgQuote(ac.Status), pgQuote(string(linkedJSON)),
		pgQuote(ac.UpdatedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return AcceptanceCriterionRecord{}, err
	}
	return ac, nil
}

// ListAcceptanceCriteria lists ACCEPTANCE_CRITERION rows scoped strictly to tenantID.
func (p *PostgresStore) ListAcceptanceCriteria(ctx context.Context, tenantID, suiteID string) ([]AcceptanceCriterionRecord, error) {
	where := fmt.Sprintf(`tenant_id = %s`, pgQuote(tenantID))
	if s := strings.TrimSpace(suiteID); s != "" {
		where += fmt.Sprintf(` AND suite_id = %s`, pgQuote(s))
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", ac_id AS "acId", suite_id AS "suiteId", title, source_ref AS "sourceRef", status, linked_test_ids_json AS "linkedTestIds", updated_at AS "updatedAt" FROM acceptance_criteria WHERE %s ORDER BY ac_id ASC) t;`, where)
	var rows []AcceptanceCriterionRecord
	if err := p.queryJSON(ctx, q, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// RecordModelInvocation appends a tenant-scoped MODEL_INVOCATION telemetry entry to PostgreSQL.
func (p *PostgresStore) RecordModelInvocation(ctx context.Context, inv ModelInvocationRecord) (ModelInvocationRecord, error) {
	if inv.RecordedAt.IsZero() {
		inv.RecordedAt = time.Now().UTC()
	}
	q := fmt.Sprintf(`
INSERT INTO model_invocations (
  tenant_id, invocation_id, run_id, test_id, role_id, provider, model,
  tokens_in, tokens_out, cost_usd, latency_ms, recorded_at
) VALUES (
  %s, %s, %s, %s, %s, %s, %s,
  %d, %d, %s, %d, %s
) ON CONFLICT (tenant_id, invocation_id) DO NOTHING;`,
		pgQuote(inv.TenantID), pgQuote(inv.InvocationID), pgQuote(inv.RunID), pgQuote(inv.TestID),
		pgQuote(inv.RoleID), pgQuote(inv.Provider), pgQuote(inv.Model),
		inv.TokensIn, inv.TokensOut, strconv.FormatFloat(inv.CostUSD, 'f', 6, 64),
		inv.LatencyMS, pgQuote(inv.RecordedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := p.execSQL(ctx, q); err != nil {
		return ModelInvocationRecord{}, err
	}
	return inv, nil
}

// ListModelInvocations lists MODEL_INVOCATION rows scoped strictly to tenantID.
func (p *PostgresStore) ListModelInvocations(ctx context.Context, tenantID, runID string) ([]ModelInvocationRecord, error) {
	where := fmt.Sprintf(`tenant_id = %s`, pgQuote(tenantID))
	if r := strings.TrimSpace(runID); r != "" {
		where += fmt.Sprintf(` AND run_id = %s`, pgQuote(r))
	}
	q := fmt.Sprintf(`SELECT COALESCE(json_agg(t), '[]'::json) FROM (SELECT tenant_id AS "tenantId", invocation_id AS "invocationId", run_id AS "runId", test_id AS "testId", role_id AS "roleId", provider, model, tokens_in AS "tokensIn", tokens_out AS "tokensOut", cost_usd AS "costUsd", latency_ms AS "latencyMs", recorded_at AS "recordedAt" FROM model_invocations WHERE %s ORDER BY recorded_at ASC, id ASC) t;`, where)
	var rows []ModelInvocationRecord
	if err := p.queryJSON(ctx, q, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (p *PostgresStore) execSQL(ctx context.Context, sqlText string) error {
	cmd := exec.CommandContext(ctx, p.psqlBin, "-X", "-v", "ON_ERROR_STOP=1", "-q", p.dsn)
	cmd.Stdin = strings.NewReader(sqlText)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("psql exec failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (p *PostgresStore) queryJSON(ctx context.Context, sqlText string, dst any) error {
	cmd := exec.CommandContext(ctx, p.psqlBin, "-X", "-v", "ON_ERROR_STOP=1", "-A", "-t", "-q", p.dsn)
	cmd.Stdin = strings.NewReader(sqlText)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("psql query failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	trimmed := bytes.TrimSpace(stdout.Bytes())
	if len(trimmed) == 0 {
		return nil
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("decode psql JSON output: %w", err)
	}
	return nil
}

func pgQuote(s string) string {
	clean := strings.ReplaceAll(s, "\x00", "")
	clean = strings.ReplaceAll(clean, "'", "''")
	return "'" + clean + "'"
}
