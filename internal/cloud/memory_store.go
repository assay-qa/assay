package cloud

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/triage"
)

type tenantBucket struct {
	suites           map[string]SuiteRecord
	tests            map[string]TestRecord
	runs             []RunRecord
	flakes           map[string]FlakeRecordEntry
	evidence         map[string]EvidenceRecord
	approvals        map[string]ApprovalRecord
	acs              map[string]AcceptanceCriterionRecord
	modelInvocations []ModelInvocationRecord
}

func newTenantBucket() *tenantBucket {
	return &tenantBucket{
		suites:    make(map[string]SuiteRecord),
		tests:     make(map[string]TestRecord),
		flakes:    make(map[string]FlakeRecordEntry),
		evidence:  make(map[string]EvidenceRecord),
		approvals: make(map[string]ApprovalRecord),
		acs:       make(map[string]AcceptanceCriterionRecord),
	}
}

// MemoryStore provides a thread-safe multi-tenant Store implementation for fast unit tests and single-node dev runs.
type MemoryStore struct {
	mu      sync.RWMutex
	window  int
	tenants map[string]*tenantBucket
}

// NewMemoryStore constructs an isolated multi-tenant MemoryStore with rolling flake window W (default 20).
func NewMemoryStore(window int) *MemoryStore {
	if window <= 1 {
		window = triage.DefaultFlakeWindow
	}
	return &MemoryStore{
		window:  window,
		tenants: make(map[string]*tenantBucket),
	}
}

func (m *MemoryStore) bucketLocked(tenantID string) (*tenantBucket, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	b, ok := m.tenants[tid]
	if !ok {
		b = newTenantBucket()
		m.tenants[tid] = b
	}
	return b, nil
}

func (m *MemoryStore) getBucketRead(tenantID string) (*tenantBucket, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	b := m.tenants[tid]
	return b, nil
}

// UpsertSuite inserts or updates a SUITE record scoped to TenantID.
func (m *MemoryStore) UpsertSuite(_ context.Context, suite SuiteRecord) (SuiteRecord, error) {
	if strings.TrimSpace(suite.SuiteID) == "" || strings.TrimSpace(suite.Name) == "" {
		return SuiteRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "suiteId and name are required"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(suite.TenantID)
	if err != nil {
		return SuiteRecord{}, err
	}
	now := time.Now().UTC()
	if existing, ok := b.suites[suite.SuiteID]; ok && !existing.CreatedAt.IsZero() {
		suite.CreatedAt = existing.CreatedAt
	} else if suite.CreatedAt.IsZero() {
		suite.CreatedAt = now
	}
	if suite.UpdatedAt.IsZero() {
		suite.UpdatedAt = now
	}
	b.suites[suite.SuiteID] = suite
	return suite, nil
}

// ListSuites returns all suites belonging to tenantID.
func (m *MemoryStore) ListSuites(_ context.Context, tenantID string) ([]SuiteRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	out := make([]SuiteRecord, 0, len(b.suites))
	for _, s := range b.suites {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SuiteID < out[j].SuiteID })
	return out, nil
}

// UpsertTest inserts or updates a TEST record scoped to TenantID.
func (m *MemoryStore) UpsertTest(_ context.Context, test TestRecord) (TestRecord, error) {
	if strings.TrimSpace(test.TestID) == "" || strings.TrimSpace(test.Title) == "" {
		return TestRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "testId and title are required"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(test.TenantID)
	if err != nil {
		return TestRecord{}, err
	}
	now := time.Now().UTC()
	if existing, ok := b.tests[test.TestID]; ok && !existing.CreatedAt.IsZero() {
		test.CreatedAt = existing.CreatedAt
	} else if test.CreatedAt.IsZero() {
		test.CreatedAt = now
	}
	if test.UpdatedAt.IsZero() {
		test.UpdatedAt = now
	}
	test.ACRefs = append([]string(nil), test.ACRefs...)
	b.tests[test.TestID] = test
	return test, nil
}

// ListTests returns tests belonging to tenantID, optionally filtered by suiteID.
func (m *MemoryStore) ListTests(_ context.Context, tenantID, suiteID string) ([]TestRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	filterSuite := strings.TrimSpace(suiteID)
	out := make([]TestRecord, 0, len(b.tests))
	for _, t := range b.tests {
		if filterSuite != "" && t.SuiteID != filterSuite {
			continue
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TestID < out[j].TestID })
	return out, nil
}

// RecordRun appends a RUN record and recomputes the rolling FLAKE_RECORD for (tenantID, testID).
func (m *MemoryStore) RecordRun(_ context.Context, run RunRecord) (RunRecord, FlakeRecordEntry, error) {
	if strings.TrimSpace(run.RunID) == "" || strings.TrimSpace(run.TestID) == "" {
		return RunRecord{}, FlakeRecordEntry{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "runId and testId are required"}
	}
	if run.RecordedAt.IsZero() {
		run.RecordedAt = time.Now().UTC()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(run.TenantID)
	if err != nil {
		return RunRecord{}, FlakeRecordEntry{}, err
	}

	b.runs = append(b.runs, run)

	flake := b.flakes[run.TestID]
	flake.TenantID = run.TenantID
	flake.TestID = run.TestID
	flake.WindowSize = m.window
	flake.History = append(flake.History, triage.RunObservation{
		RunID:       run.RunID,
		TestID:      run.TestID,
		Passed:      run.Passed,
		FlakyPass:   run.FlakyPass,
		RetriesUsed: run.RetriesUsed,
		ErrorCode:   run.ErrorCode,
		DurationMS:  run.DurationMS,
		RecordedAt:  run.RecordedAt,
	})
	if len(flake.History) > m.window {
		flake.History = flake.History[len(flake.History)-m.window:]
	}

	flips, flakyPasses := 0, 0
	for i, item := range flake.History {
		if i > 0 && item.Passed != flake.History[i-1].Passed {
			flips++
		}
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			flakyPasses++
		}
	}
	consecutiveFlaky := 0
	for i := len(flake.History) - 1; i >= 0; i-- {
		item := flake.History[i]
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			consecutiveFlaky++
		} else {
			break
		}
	}

	score := triage.ComputeFlakeScore(flips, flakyPasses, m.window)
	status := triage.ClassifyFlakeStatus(score, consecutiveFlaky)
	flake.TotalRuns = len(flake.History)
	flake.Flips = flips
	flake.FlakyPasses = flakyPasses
	flake.ConsecutiveFlakyPasses = consecutiveFlaky
	flake.FlakeScore = score
	flake.Status = status
	flake.Quarantined = status == triage.StatusQuarantined
	flake.UpdatedAt = time.Now().UTC()

	b.flakes[run.TestID] = flake
	return run, flake, nil
}

// ListRuns returns recorded runs belonging strictly to tenantID (newest first).
func (m *MemoryStore) ListRuns(_ context.Context, tenantID, testID string, limit int) ([]RunRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	filterTest := strings.TrimSpace(testID)
	var out []RunRecord
	for i := len(b.runs) - 1; i >= 0; i-- {
		r := b.runs[i]
		if filterTest != "" && r.TestID != filterTest {
			continue
		}
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListFlakeRecords returns rolling flake records scoped to tenantID.
func (m *MemoryStore) ListFlakeRecords(_ context.Context, tenantID string) ([]FlakeRecordEntry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	out := make([]FlakeRecordEntry, 0, len(b.flakes))
	for _, f := range b.flakes {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TestID < out[j].TestID })
	return out, nil
}

// PutEvidence admits a scrubbed Evidence Bundle strictly enforcing SRS-013 redactionVerified == true.
func (m *MemoryStore) PutEvidence(_ context.Context, rec EvidenceRecord) (EvidenceRecord, error) {
	if !rec.RedactionVerified || !rec.Manifest.RedactionSummary.RedactionVerified {
		return EvidenceRecord{}, &CloudError{
			Code:       ErrCodeRedactionRequired,
			HTTPStatus: http.StatusUnprocessableEntity,
			Message:    "refusing unredacted Evidence Bundle: redactionVerified=true is required (SRS-013)",
		}
	}
	if strings.TrimSpace(rec.EvidenceID) == "" || strings.TrimSpace(rec.RunID) == "" || strings.TrimSpace(rec.TestID) == "" {
		return EvidenceRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "evidenceId, runId, and testId are required"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(rec.TenantID)
	if err != nil {
		return EvidenceRecord{}, err
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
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
	rec.ArtifactPaths = append([]string(nil), rec.ArtifactPaths...)
	b.evidence[rec.EvidenceID] = rec
	return rec, nil
}

// CompleteEvidence marks a tenant-owned Evidence Bundle AVAILABLE once artifacts are uploaded.
func (m *MemoryStore) CompleteEvidence(_ context.Context, tenantID, evidenceID string, uploadedAt time.Time) (EvidenceRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(tenantID)
	if err != nil {
		return EvidenceRecord{}, err
	}
	rec, ok := b.evidence[evidenceID]
	if !ok || rec.DeletedAt != nil {
		return EvidenceRecord{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("evidence %q not found for tenant", evidenceID)}
	}
	if uploadedAt.IsZero() {
		uploadedAt = time.Now().UTC()
	}
	rec.Status = "AVAILABLE"
	rec.UploadedAt = &uploadedAt
	b.evidence[evidenceID] = rec
	return rec, nil
}

// GetEvidence retrieves a non-deleted Evidence Bundle scoped strictly to tenantID.
func (m *MemoryStore) GetEvidence(_ context.Context, tenantID, evidenceID string) (EvidenceRecord, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return EvidenceRecord{}, false, err
	}
	rec, ok := b.evidence[evidenceID]
	if !ok || rec.DeletedAt != nil {
		return EvidenceRecord{}, false, nil
	}
	return rec, true, nil
}

// ListEvidence lists active (non-deleted) Evidence Bundles scoped strictly to tenantID.
func (m *MemoryStore) ListEvidence(_ context.Context, tenantID, runID string) ([]EvidenceRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	filterRun := strings.TrimSpace(runID)
	var out []EvidenceRecord
	for _, rec := range b.evidence {
		if rec.DeletedAt != nil {
			continue
		}
		if filterRun != "" && rec.RunID != filterRun {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// PurgeExpiredEvidence marks expired (90-day TTL elapsed) Evidence Bundles deleted and returns them for object cleanup.
func (m *MemoryStore) PurgeExpiredEvidence(_ context.Context, now time.Time) ([]EvidenceRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var purged []EvidenceRecord
	for _, b := range m.tenants {
		for id, rec := range b.evidence {
			if rec.DeletedAt != nil {
				continue
			}
			if !rec.ExpiresAt.After(now) {
				ts := now.UTC()
				rec.Status = "DELETED"
				rec.DeletedAt = &ts
				b.evidence[id] = rec
				purged = append(purged, rec)
			}
		}
	}
	sort.Slice(purged, func(i, j int) bool { return purged[i].ObjectPrefix < purged[j].ObjectPrefix })
	return purged, nil
}

// UpsertApproval stores or updates a tenant-scoped self-heal APPROVAL entity.
func (m *MemoryStore) UpsertApproval(_ context.Context, rec ApprovalRecord) (ApprovalRecord, error) {
	if strings.TrimSpace(rec.ApprovalID) == "" || strings.TrimSpace(rec.RunID) == "" || strings.TrimSpace(rec.TestID) == "" {
		return ApprovalRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "approvalId, runId, and testId are required"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(rec.TenantID)
	if err != nil {
		return ApprovalRecord{}, err
	}
	now := time.Now().UTC()
	if existing, ok := b.approvals[rec.ApprovalID]; ok && !existing.CreatedAt.IsZero() {
		rec.CreatedAt = existing.CreatedAt
	} else if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
	}
	if rec.Status == "" {
		rec.Status = heal.StatusDraft
	}
	b.approvals[rec.ApprovalID] = rec
	return rec, nil
}

// ListApprovals returns APPROVAL records scoped strictly to tenantID.
func (m *MemoryStore) ListApprovals(_ context.Context, tenantID, status string) ([]ApprovalRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	filterStatus := strings.ToUpper(strings.TrimSpace(status))
	var out []ApprovalRecord
	for _, rec := range b.approvals {
		if filterStatus != "" && strings.ToUpper(rec.Status) != filterStatus {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ApprovalID < out[j].ApprovalID })
	return out, nil
}

// DecideApproval enforces ADR-007 two-tier RBAC on tenant-owned self-heal APPROVAL records.
func (m *MemoryStore) DecideApproval(_ context.Context, tenantID, approvalID, decision, role, actor, comment string, now time.Time) (ApprovalRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(tenantID)
	if err != nil {
		return ApprovalRecord{}, err
	}
	rec, ok := b.approvals[approvalID]
	if !ok {
		return ApprovalRecord{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("approval %q not found for tenant", approvalID)}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	normDecision := strings.ToUpper(strings.TrimSpace(decision))
	switch normDecision {
	case "REJECT":
		rec.Status = heal.StatusRejected
		rec.ApprovedByRole = strings.ToLower(strings.TrimSpace(role))
		rec.ApprovedByActor = strings.TrimSpace(actor)
		rec.AuditReason = strings.TrimSpace(comment)
		rec.UpdatedAt = now
		rec.DecidedAt = &now
		b.approvals[approvalID] = rec
		return rec, nil
	case "APPROVE":
		risk := heal.RiskAssessment{
			EffectivePatchType:   rec.PatchType,
			RequiresLeadApproval: rec.RequiresLeadApproval || rec.PatchType == heal.PatchExpectationChange,
			RequiredRole:         heal.RequiredApprover(rec.PatchType),
		}
		if rec.Draft.Risk != nil && (rec.Draft.Risk.RequiresLeadApproval || rec.Draft.Risk.EffectivePatchType == heal.PatchExpectationChange) {
			risk = *rec.Draft.Risk
		}
		eval := heal.EvaluateApproval(role, risk, comment)
		if !eval.Approved {
			return ApprovalRecord{}, &CloudError{
				Code:       eval.ErrorCode,
				HTTPStatus: eval.HTTPStatus,
				Message:    eval.Reason,
			}
		}
		rec.Status = heal.StatusApplied
		rec.ApprovedByRole = eval.ApprovedByRole
		rec.ApprovedByActor = strings.TrimSpace(actor)
		rec.AuditReason = eval.AuditReason
		rec.Draft.Approval = &eval
		rec.Draft.Status = heal.StatusApplied
		rec.UpdatedAt = now
		rec.DecidedAt = &now
		b.approvals[approvalID] = rec
		return rec, nil
	default:
		return ApprovalRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "decision must be APPROVE or REJECT"}
	}
}

// UpsertAcceptanceCriterion stores or updates a tenant-scoped ACCEPTANCE_CRITERION entity.
func (m *MemoryStore) UpsertAcceptanceCriterion(_ context.Context, ac AcceptanceCriterionRecord) (AcceptanceCriterionRecord, error) {
	if strings.TrimSpace(ac.ACID) == "" || strings.TrimSpace(ac.Title) == "" {
		return AcceptanceCriterionRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "acId and title are required"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(ac.TenantID)
	if err != nil {
		return AcceptanceCriterionRecord{}, err
	}
	if ac.UpdatedAt.IsZero() {
		ac.UpdatedAt = time.Now().UTC()
	}
	ac.LinkedTestIDs = append([]string(nil), ac.LinkedTestIDs...)
	b.acs[ac.ACID] = ac
	return ac, nil
}

// ListAcceptanceCriteria returns ACCEPTANCE_CRITERION entries scoped strictly to tenantID.
func (m *MemoryStore) ListAcceptanceCriteria(_ context.Context, tenantID, suiteID string) ([]AcceptanceCriterionRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	filterSuite := strings.TrimSpace(suiteID)
	var out []AcceptanceCriterionRecord
	for _, ac := range b.acs {
		if filterSuite != "" && ac.SuiteID != filterSuite {
			continue
		}
		out = append(out, ac)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ACID < out[j].ACID })
	return out, nil
}

// RecordModelInvocation appends a tenant-scoped MODEL_INVOCATION telemetry entry.
func (m *MemoryStore) RecordModelInvocation(_ context.Context, inv ModelInvocationRecord) (ModelInvocationRecord, error) {
	if strings.TrimSpace(inv.InvocationID) == "" || strings.TrimSpace(inv.RoleID) == "" || strings.TrimSpace(inv.Model) == "" {
		return ModelInvocationRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invocationId, roleId, and model are required"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucketLocked(inv.TenantID)
	if err != nil {
		return ModelInvocationRecord{}, err
	}
	if inv.RecordedAt.IsZero() {
		inv.RecordedAt = time.Now().UTC()
	}
	b.modelInvocations = append(b.modelInvocations, inv)
	return inv, nil
}

// ListModelInvocations returns MODEL_INVOCATION entries scoped strictly to tenantID.
func (m *MemoryStore) ListModelInvocations(_ context.Context, tenantID, runID string) ([]ModelInvocationRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.getBucketRead(tenantID)
	if err != nil || b == nil {
		return nil, err
	}
	filterRun := strings.TrimSpace(runID)
	var out []ModelInvocationRecord
	for _, inv := range b.modelInvocations {
		if filterRun != "" && inv.RunID != filterRun {
			continue
		}
		out = append(out, inv)
	}
	return out, nil
}
