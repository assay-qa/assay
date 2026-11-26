// Package heal defines approval-gated RFC 6902 self-healing patch contracts (TSD-MOD-09, ADR-007).
package heal

// PatchType classifies proposed repairs by risk level.
type PatchType string

const (
	PatchLocatorUpdate     PatchType = "LOCATOR_UPDATE"
	PatchStepSplit         PatchType = "STEP_SPLIT"
	PatchExpectationChange PatchType = "EXPECTATION_CHANGE"
)

// ApproverAnalyst and ApproverLead represent the two human approval tiers (ADR-007).
const (
	ApproverAnalyst = "analyst"
	ApproverLead    = "lead"
)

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

// RequiredApprover enforces ADR-007: expectation changes always require Lead approval.
func RequiredApprover(pt PatchType) string {
	if pt == PatchExpectationChange {
		return ApproverLead
	}
	return ApproverAnalyst
}
