// Package runner defines the deterministic execution state machine contracts (TSD-MOD-04).
package runner

import (
	"context"

	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/verifier"
)

// State identifies each stage of Assay's deterministic-first execution loop.
type State string

const (
	StateInitSession     State = "INIT_SESSION"
	StateObserve         State = "OBSERVE"
	StateAct             State = "ACT"
	StateVerifyDelivery  State = "VERIFY_DELIVERY"
	StateObserveRecovery State = "OBSERVE_RECOVERY"
	StateVerifyHard      State = "VERIFY_HARD"
	StateJudgeSoft       State = "JUDGE_SOFT"
	StateNeedsReview     State = "NEEDS_REVIEW"
	StateFailRecord      State = "FAIL_RECORD"
	StateTriageAI        State = "TRIAGE_AI"
	StatePassRecord      State = "PASS_RECORD"
	StateAborted         State = "ABORTED"
)

// StepResult records the execution outcome and Hard/Soft assertion evaluations for a single step.
type StepResult struct {
	StepID      string                     `json:"stepId"`
	Order       int                        `json:"order"`
	Intent      string                     `json:"intent"`
	Action      string                     `json:"action"`
	State       State                      `json:"state"`
	Passed      bool                       `json:"passed"`
	NeedsReview bool                       `json:"needsReview,omitempty"`
	RetriesUsed int                        `json:"retriesUsed,omitempty"`
	MatchedBy   string                     `json:"matchedBy,omitempty"`
	Assertions  []verifier.AssertionResult `json:"assertions,omitempty"`
	ErrorCode   string                     `json:"errorCode,omitempty"`
	Error       string                     `json:"error,omitempty"`
	DurationMS  int64                      `json:"durationMs"`
}

// RunResult summarizes a completed deterministic or AI-triaged spec run.
type RunResult struct {
	RunID                string       `json:"runId"`
	TestID               string       `json:"testId"`
	SpecFile             string       `json:"specFile,omitempty"`
	SessionID            string       `json:"sessionId,omitempty"`
	FinalState           State        `json:"finalState"`
	Passed               bool         `json:"passed"`
	FlakyPass            bool         `json:"flakyPass,omitempty"`
	TestRetriesUsed      int          `json:"testRetriesUsed,omitempty"`
	NeedsReview          bool         `json:"needsReview,omitempty"`
	AIAssisted           bool         `json:"aiAssisted,omitempty"`
	LLMCalls             int          `json:"llmCalls"`
	LLMCostUSD           float64      `json:"llmCostUsd"`
	StepsPassed          int          `json:"stepsPassed"`
	StepsTotal           int          `json:"stepsTotal"`
	DurationMS           int64        `json:"durationMs"`
	EvidenceManifestPath string       `json:"evidenceManifestPath,omitempty"`
	AuthStrategy         string       `json:"authStrategy,omitempty"`
	AuthGuidance         string       `json:"authGuidance,omitempty"`
	ErrorCode            string       `json:"errorCode,omitempty"`
	Error                string       `json:"error,omitempty"`
	Steps                []StepResult `json:"steps,omitempty"`
}

// Runner executes validated assay.test.v1 specs without calling LLMs on Hard passes (ADR-001).
type Runner interface {
	Execute(ctx context.Context, s *spec.TestSpec) (RunResult, error)
}
