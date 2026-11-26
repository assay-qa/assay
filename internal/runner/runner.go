// Package runner defines the deterministic execution state machine contracts (TSD-MOD-04).
package runner

import (
	"context"

	"github.com/assay-qa/assay/internal/spec"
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
	StateFailRecord      State = "FAIL_RECORD"
	StateTriageAI        State = "TRIAGE_AI"
	StatePassRecord      State = "PASS_RECORD"
	StateAborted         State = "ABORTED"
)

// RunResult summarizes a completed deterministic or AI-triaged spec run.
type RunResult struct {
	RunID       string `json:"runId"`
	TestID      string `json:"testId"`
	FinalState  State  `json:"finalState"`
	Passed      bool   `json:"passed"`
	LLMCalls    int    `json:"llmCalls"`
	StepsPassed int    `json:"stepsPassed"`
	StepsTotal  int    `json:"stepsTotal"`
	DurationMS  int64  `json:"durationMs"`
}

// Runner executes validated assay.test.v1 specs without calling LLMs on Hard passes (ADR-001).
type Runner interface {
	Execute(ctx context.Context, s *spec.TestSpec) (RunResult, error)
}
