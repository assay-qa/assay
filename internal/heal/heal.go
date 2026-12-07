// Package heal defines approval-gated RFC 6902 self-healing patch contracts (TSD-MOD-09, ADR-007).
package heal

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

// PatchType classifies proposed repairs by risk level.
type PatchType string

const (
	PatchLocatorUpdate     PatchType = "LOCATOR_UPDATE"
	PatchStepSplit         PatchType = "STEP_SPLIT"
	PatchExpectationChange PatchType = "EXPECTATION_CHANGE"
)

// ApproverAnalyst, ApproverAuthor, ApproverLead, and ApproverAdmin represent the RBAC approval roles (ADR-007, SRS-026).
const (
	ApproverAnalyst = "analyst"
	ApproverAuthor  = "author"
	ApproverLead    = "lead"
	ApproverAdmin   = "admin"
)

const (
	// MinTriggerConfidence is the minimum ROLE-05 UI_DRIFT confidence allowed to trigger self-healing (TSD-MOD-09 §8.1).
	MinTriggerConfidence = 0.75

	// ErrCodeLeadRequired is returned when a non-Lead attempts to approve an EXPECTATION_CHANGE patch (ADR-007).
	ErrCodeLeadRequired = "ASY-AUTH-LEAD_REQ"
	// ErrCodeInvalidRole is returned when an unknown approver role is supplied.
	ErrCodeInvalidRole = "ASY-AUTH-INVALID_ROLE"
	// ErrCodeHealBlocked indicates self-healing is barred (e.g., PRODUCT_BUG, 5xx backend error, or low confidence).
	ErrCodeHealBlocked = "ASY-HEAL-BLOCKED"
	// ErrCodeDryRunFailed indicates the mandatory $0-LLM Dry-Run deterministic replay failed.
	ErrCodeDryRunFailed = "ASY-HEAL-DRYRUN"

	// SchemaVersionDraftV1 identifies persisted heal draft artifacts.
	SchemaVersionDraftV1 = "assay.heal.draft.v1"

	StatusDraft        = "DRAFT"
	StatusBlocked      = "BLOCKED"
	StatusDryRunPassed = "DRY_RUN_PASSED"
	StatusDryRunFailed = "DRY_RUN_FAILED"
	StatusRejected     = "REJECTED"
	StatusApplied      = "APPLIED"
)

// BlockedError reports why ROLE-06 self-healing was blocked by deterministic safety policy.
type BlockedError struct {
	Code     string
	Category triage.Category
	Reason   string
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("%s: self-healing blocked (%s): %s", e.Code, e.Category, e.Reason)
}

// ApprovalError reports an RBAC gate rejection during ADR-007 approval evaluation.
type ApprovalError struct {
	Code       string
	HTTPStatus int
	Message    string
}

func (e *ApprovalError) Error() string {
	return fmt.Sprintf("%s (HTTP %d): %s", e.Code, e.HTTPStatus, e.Message)
}

// DryRunError reports a failure during mandatory Dry-Run deterministic replay.
type DryRunError struct {
	Code      string
	Message   string
	RunResult runner.RunResult
}

func (e *DryRunError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// JSONPatchOp represents one RFC 6902 operation against an assay.test.v1 document.
type JSONPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// Proposal mirrors ROLE-06 output validated before Dry-Run Replay and human approval.
type Proposal struct {
	PatchType            PatchType     `json:"patchType"`
	RequiresLeadApproval bool          `json:"requiresLeadApproval"`
	StepID               string        `json:"stepId"`
	JSONPatchOps         []JSONPatchOp `json:"jsonPatchOps"`
	Rationale            string        `json:"rationale"`
	CitedRef             string        `json:"citedRef"`
}

// RiskAssessment captures deterministic AST/structural inspection of a patch proposal (ADR-007).
type RiskAssessment struct {
	EffectivePatchType   PatchType `json:"effectivePatchType"`
	RequiresLeadApproval bool      `json:"requiresLeadApproval"`
	RequiredRole         string    `json:"requiredRole"`
	OverrodeModelClaim   bool      `json:"overrodeModelClaim"`
	Reason               string    `json:"reason,omitempty"`
}

// ApprovalDecision records the outcome of the ADR-007 Analyst vs Lead RBAC check.
type ApprovalDecision struct {
	Approved       bool   `json:"approved"`
	HTTPStatus     int    `json:"httpStatus"`
	ErrorCode      string `json:"errorCode,omitempty"`
	ApprovedByRole string `json:"approvedByRole,omitempty"`
	AuditReason    string `json:"auditReason,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// DryRunResult summarizes the mandatory $0-LLM deterministic replay verdict before patch commit.
type DryRunResult struct {
	Passed    bool             `json:"passed"`
	ExitCode  int              `json:"exitCode"`
	LLMCalls  int              `json:"llmCalls"`
	RunResult runner.RunResult `json:"runResult"`
	Error     string           `json:"error,omitempty"`
}

// HealDraft persists a proposed repair, unified diff, risk classification, and gate status in an Evidence Bundle.
type HealDraft struct {
	SchemaVersion string            `json:"schemaVersion"`
	RunID         string            `json:"runId"`
	TestID        string            `json:"testId"`
	SpecFile      string            `json:"specFile"`
	BaseURL       string            `json:"baseUrl,omitempty"`
	FailingStepID string            `json:"failingStepId,omitempty"`
	Status        string            `json:"status"`
	BlockedReason string            `json:"blockedReason,omitempty"`
	Triage        *triage.Report    `json:"triage,omitempty"`
	Proposal      *Proposal         `json:"proposal,omitempty"`
	Risk          *RiskAssessment   `json:"risk,omitempty"`
	UnifiedDiff   string            `json:"unifiedDiff,omitempty"`
	Source        string            `json:"source,omitempty"`
	Provider      string            `json:"provider,omitempty"`
	Model         string            `json:"model,omitempty"`
	TokensIn      int               `json:"tokensIn,omitempty"`
	TokensOut     int               `json:"tokensOut,omitempty"`
	CostUSD       float64           `json:"costUsd"`
	RetriesUsed   int               `json:"retriesUsed,omitempty"`
	Approval      *ApprovalDecision `json:"approval,omitempty"`
	DryRun        *DryRunResult     `json:"dryRun,omitempty"`
	UpdatedAt     string            `json:"updatedAt"`
}

// RequiredApprover enforces ADR-007: expectation changes always require Lead approval.
func RequiredApprover(pt PatchType) string {
	if pt == PatchExpectationChange {
		return ApproverLead
	}
	return ApproverAnalyst
}

// CanTriggerHeal enforces TSD-MOD-09 §8.1: trigger strictly on UI_DRIFT (>= 0.75) with a clean backend (no 5xx)
// and clean client state; strictly blocked on PRODUCT_BUG and non-drift failures.
func CanTriggerHeal(rep triage.Report, bctx triage.BundleContext) (bool, string) {
	if rep.Category == triage.CategoryProductBug {
		return false, "self-healing is strictly prohibited on PRODUCT_BUG failures"
	}
	if rep.Category != triage.CategoryUIDrift {
		return false, fmt.Sprintf("self-healing requires UI_DRIFT category (got %q)", rep.Category)
	}
	if rep.Confidence < MinTriggerConfidence {
		return false, fmt.Sprintf("UI_DRIFT confidence %.2f is below minimum threshold %.2f", rep.Confidence, MinTriggerConfidence)
	}
	for _, r := range bctx.FailedOrKeyRequests {
		if r.Status >= 500 {
			return false, fmt.Sprintf("clean backend required: observed HTTP %d on %s %s (%s)", r.Status, r.Method, r.URL, r.ID)
		}
	}
	if len(bctx.PageErrors) > 0 {
		return false, fmt.Sprintf("clean client state required: observed %d uncaught page error(s)", len(bctx.PageErrors))
	}
	return true, ""
}

// ClassifyPatchRisk deterministically inspects RFC 6902 patch paths and (when available) before/after
// spec ASTs so any change to assertions, expectations, baselines, or budgets forces EXPECTATION_CHANGE.
func ClassifyPatchRisk(ops []JSONPatchOp, claimed PatchType, origSpec, patchedSpec *spec.TestSpec) RiskAssessment {
	var reasons []string

	for _, op := range ops {
		if seg, matched := matchSensitivePathSegment(op.Path); matched {
			reasons = append(reasons, fmt.Sprintf("patch op %s %q touches protected field %q", op.Op, op.Path, seg))
		}
	}

	if origSpec != nil && patchedSpec != nil {
		if structReasons := compareSpecExpectations(origSpec, patchedSpec); len(structReasons) > 0 {
			reasons = append(reasons, structReasons...)
		}
	}

	touchesExpectation := len(reasons) > 0
	if touchesExpectation || claimed == PatchExpectationChange {
		reason := "patch classified as EXPECTATION_CHANGE"
		if len(reasons) > 0 {
			reason = strings.Join(reasons, "; ")
		}
		return RiskAssessment{
			EffectivePatchType:   PatchExpectationChange,
			RequiresLeadApproval: true,
			RequiredRole:         ApproverLead,
			OverrodeModelClaim:   claimed != PatchExpectationChange,
			Reason:               reason,
		}
	}

	effective := PatchLocatorUpdate
	if claimed == PatchStepSplit {
		effective = PatchStepSplit
	}
	return RiskAssessment{
		EffectivePatchType:   effective,
		RequiresLeadApproval: false,
		RequiredRole:         ApproverAnalyst,
		OverrodeModelClaim:   false,
		Reason:               fmt.Sprintf("patch limited to %s without assertion/expectation changes", effective),
	}
}

// EvaluateApproval enforces the ADR-007 two-tier human approval gate (Author/Analyst vs Lead/Admin).
func EvaluateApproval(approverRole string, risk RiskAssessment, auditReason string) ApprovalDecision {
	role := strings.ToLower(strings.TrimSpace(approverRole))
	if role != ApproverAnalyst && role != ApproverAuthor && role != ApproverLead && role != ApproverAdmin {
		return ApprovalDecision{
			Approved:   false,
			HTTPStatus: 403,
			ErrorCode:  ErrCodeInvalidRole,
			Reason:     fmt.Sprintf("invalid approver role %q (expected %q, %q, %q, or %q)", approverRole, ApproverAnalyst, ApproverAuthor, ApproverLead, ApproverAdmin),
		}
	}

	isLeadOrAdmin := role == ApproverLead || role == ApproverAdmin
	if risk.RequiresLeadApproval && !isLeadOrAdmin {
		return ApprovalDecision{
			Approved:   false,
			HTTPStatus: 403,
			ErrorCode:  ErrCodeLeadRequired,
			Reason:     "EXPECTATION_CHANGE requires QA Lead approval; non-Lead rejected (ASY-AUTH-LEAD_REQ)",
		}
	}

	return ApprovalDecision{
		Approved:       true,
		HTTPStatus:     200,
		ApprovedByRole: role,
		AuditReason:    strings.TrimSpace(auditReason),
	}
}

func matchSensitivePathSegment(path string) (string, bool) {
	sensitive := map[string]bool{
		"assertions":          true,
		"expected":            true,
		"baseline":            true,
		"baselines":           true,
		"confidencethreshold": true,
		"mode":                true,
		"kind":                true,
		"budget":              true,
	}

	tokens := parsePointerTokensRaw(path)
	for _, tok := range tokens {
		norm := strings.ToLower(strings.TrimSpace(tok))
		if sensitive[norm] {
			return tok, true
		}
	}
	return "", false
}

func parsePointerTokensRaw(path string) []string {
	if !strings.HasPrefix(path, "/") {
		return nil
	}
	parts := strings.Split(path[1:], "/")
	out := make([]string, len(parts))
	for i, p := range parts {
		p = strings.ReplaceAll(p, "~1", "/")
		p = strings.ReplaceAll(p, "~0", "~")
		out[i] = p
	}
	return out
}

func compareSpecExpectations(origSpec, patchedSpec *spec.TestSpec) []string {
	var reasons []string

	if canonicalJSON(origSpec.Budget) != canonicalJSON(patchedSpec.Budget) {
		reasons = append(reasons, "patch alters spec budget")
	}

	patchedByID := make(map[string]spec.Step, len(patchedSpec.Steps))
	for _, st := range patchedSpec.Steps {
		patchedByID[st.ID] = st
	}

	for _, origStep := range origSpec.Steps {
		patchedStep, ok := patchedByID[origStep.ID]
		if !ok {
			if len(origStep.Assertions) > 0 {
				reasons = append(reasons, fmt.Sprintf("step %q with %d assertion(s) removed", origStep.ID, len(origStep.Assertions)))
			}
			continue
		}
		if canonicalAssertions(origStep.Assertions) != canonicalAssertions(patchedStep.Assertions) {
			reasons = append(reasons, fmt.Sprintf("assertions modified on step %q", origStep.ID))
		}
	}
	return reasons
}

func canonicalAssertions(a []spec.Assertion) string {
	if len(a) == 0 {
		return "[]"
	}
	b, err := json.Marshal(a)
	if err != nil {
		return ""
	}
	return string(b)
}

func canonicalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
