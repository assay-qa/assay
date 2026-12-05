package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/telemetry"
	"github.com/assay-qa/assay/internal/verifier"
)

type mockDriver struct {
	openCalled  atomic.Int32
	closeCalled atomic.Int32
	snapCalled  atomic.Int32
	execCalled  atomic.Int32
	execFn      func(ctx context.Context, step spec.Step, callNum int) (driver.ActionResult, error)
}

func (m *mockDriver) Target() driver.Target { return driver.TargetWeb }
func (m *mockDriver) ConfigureSession(driver.SessionConfig) {
}
func (m *mockDriver) OpenSession(context.Context, string) error {
	m.openCalled.Add(1)
	return nil
}
func (m *mockDriver) CloseSession(context.Context, string) error {
	m.closeCalled.Add(1)
	return nil
}
func (m *mockDriver) Snapshot(context.Context) (string, error) {
	m.snapCalled.Add(1)
	return "snap-ok", nil
}
func (m *mockDriver) ExecuteStep(ctx context.Context, step spec.Step) (driver.ActionResult, error) {
	n := int(m.execCalled.Add(1))
	return m.execFn(ctx, step, n)
}

type mockVerifier struct {
	hardCalled atomic.Int32
	softCalled atomic.Int32
	hardFn     func(a spec.Assertion) verifier.AssertionResult
	softFn     func(a spec.Assertion) verifier.AssertionResult
}

func (m *mockVerifier) EvaluateHard(_ context.Context, a spec.Assertion) (verifier.AssertionResult, error) {
	m.hardCalled.Add(1)
	if m.hardFn != nil {
		return m.hardFn(a), nil
	}
	return verifier.AssertionResult{AssertionID: a.ID, Kind: a.Kind, Mode: "hard", Verdict: verifier.VerdictPass}, nil
}

func (m *mockVerifier) EvaluateSoft(_ context.Context, a spec.Assertion, _ string) (verifier.AssertionResult, error) {
	m.softCalled.Add(1)
	if m.softFn != nil {
		return m.softFn(a), nil
	}
	return verifier.AssertionResult{AssertionID: a.ID, Kind: a.Kind, Mode: "soft", Verdict: verifier.VerdictNeedsReview}, nil
}

func baseSpec(steps []spec.Step) *spec.TestSpec {
	return &spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "tst_runner",
		Title:     "Runner test spec",
		Driver:    "web",
		Steps:     steps,
		Budget:    &spec.Budget{MaxStepRetries: 2, TimeoutMS: 5000},
	}
}

func TestRunnerHappyPathZeroLLM(t *testing.T) {
	drv := &mockDriver{
		execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
			return driver.ActionResult{OK: true, MatchedBy: "primary", Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
		},
	}
	ver := &mockVerifier{}
	r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})

	s := baseSpec([]spec.Step{
		{
			ID: "s1", Order: 1, Intent: "Open page", DriverTarget: "web", Action: "open",
			Input:      &spec.StepInput{URL: "http://127.0.0.1/cart"},
			Assertions: []spec.Assertion{{ID: "a1", Mode: "hard", Kind: "url_matches", Expected: "**/cart*"}},
		},
	})

	res, err := r.Execute(context.Background(), s)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !res.Passed || res.FinalState != StatePassRecord || res.LLMCalls != 0 || res.LLMCostUSD != 0 {
		t.Fatalf("unexpected run result: %+v", res)
	}
	if drv.closeCalled.Load() != 1 {
		t.Fatalf("expected CloseSession called once, got %d", drv.closeCalled.Load())
	}
}

func TestRunnerObserveRecoveryADR005(t *testing.T) {
	t.Run("postcondition_met_recovers_without_blind_retry", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-TIMEOUT",
					ErrorMsg:    "outcome_unknown",
					Disposition: driver.Disposition{Delivery: "unknown", Retry: driver.RetryUnknown, OutcomeUnknown: true},
				}, nil
			},
		}
		ver := &mockVerifier{
			hardFn: func(a spec.Assertion) verifier.AssertionResult {
				return verifier.AssertionResult{AssertionID: a.ID, Kind: a.Kind, Mode: "hard", Verdict: verifier.VerdictPass}
			},
		}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})

		s := baseSpec([]spec.Step{
			{
				ID: "s_pay", Order: 1, Intent: "Submit order", DriverTarget: "web", Action: "click",
				Target:     &spec.Target{Primary: spec.Locator{By: "testid", Value: "pay"}},
				Assertions: []spec.Assertion{{ID: "a_url", Mode: "hard", Kind: "url_matches", Expected: "**/confirmed*"}},
			},
		})

		res, err := r.Execute(context.Background(), s)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if !res.Passed || res.FinalState != StatePassRecord {
			t.Fatalf("expected recovery pass, got %+v", res)
		}
		if drv.execCalled.Load() != 1 {
			t.Fatalf("ADR-005 violation: expected ExecuteStep called once (no blind retry), got %d", drv.execCalled.Load())
		}
		if drv.snapCalled.Load() != 1 {
			t.Fatalf("expected Snapshot called during OBSERVE_RECOVERY, got %d", drv.snapCalled.Load())
		}
	})

	t.Run("postcondition_missing_fails_without_blind_retry", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-TIMEOUT",
					ErrorMsg:    "outcome_unknown",
					Disposition: driver.Disposition{Delivery: "unknown", Retry: driver.RetryUnsafe, OutcomeUnknown: true},
				}, nil
			},
		}
		ver := &mockVerifier{
			hardFn: func(a spec.Assertion) verifier.AssertionResult {
				return verifier.AssertionResult{AssertionID: a.ID, Kind: a.Kind, Mode: "hard", Verdict: verifier.VerdictFail}
			},
		}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})

		s := baseSpec([]spec.Step{
			{
				ID: "s_pay", Order: 1, Intent: "Submit order", DriverTarget: "web", Action: "click",
				Target:     &spec.Target{Primary: spec.Locator{By: "testid", Value: "pay"}},
				Assertions: []spec.Assertion{{ID: "a_url", Mode: "hard", Kind: "url_matches", Expected: "**/confirmed*"}},
			},
		})

		res, err := r.Execute(context.Background(), s)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.Passed || res.FinalState != StateFailRecord {
			t.Fatalf("expected FAIL_RECORD, got %+v", res)
		}
		if drv.execCalled.Load() != 1 {
			t.Fatalf("ADR-005 violation: expected ExecuteStep called once (no blind retry), got %d", drv.execCalled.Load())
		}
	})
}

func TestRunnerSafeRetryAndAbortRules(t *testing.T) {
	t.Run("stale_ref_safe_retry_succeeds", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, callNum int) (driver.ActionResult, error) {
				if callNum == 1 {
					return driver.ActionResult{
						OK:          false,
						ErrorCode:   "ASY-RUN-LOCATOR",
						ErrorMsg:    "STALE_REF",
						Disposition: driver.Disposition{Delivery: "not_delivered", Retry: driver.RetrySafe},
					}, nil
				}
				return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
			},
		}
		ver := &mockVerifier{}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})
		s := baseSpec([]spec.Step{{ID: "s1", Order: 1, Intent: "Click", DriverTarget: "web", Action: "click"}})

		res, err := r.Execute(context.Background(), s)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if !res.Passed || len(res.Steps) != 1 || res.Steps[0].RetriesUsed != 1 || drv.snapCalled.Load() != 1 {
			t.Fatalf("expected 1 safe retry with snapshot, got %+v snaps=%d", res, drv.snapCalled.Load())
		}
	})

	t.Run("policy_denied_aborts_without_retry", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-POLICY",
					ErrorMsg:    "POLICY_DENIED",
					Disposition: driver.Disposition{Delivery: "rejected", Retry: driver.RetryUnsafe},
				}, nil
			},
		}
		ver := &mockVerifier{}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})
		s := baseSpec([]spec.Step{{ID: "s1", Order: 1, Intent: "Open", DriverTarget: "web", Action: "open"}})

		res, err := r.Execute(context.Background(), s)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.FinalState != StateAborted || drv.execCalled.Load() != 1 {
			t.Fatalf("expected ABORTED with 0 retries, got %+v calls=%d", res, drv.execCalled.Load())
		}
	})

	t.Run("page_wedged_two_consecutive_timeouts", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{
					OK:          false,
					ErrorCode:   "ASY-DRV-TIMEOUT",
					ErrorMsg:    "timed out",
					Disposition: driver.Disposition{Delivery: "not_delivered", Retry: driver.RetrySafe},
				}, nil
			},
		}
		ver := &mockVerifier{}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})
		s := baseSpec([]spec.Step{{ID: "s1", Order: 1, Intent: "Wait", DriverTarget: "web", Action: "wait"}})

		res, err := r.Execute(context.Background(), s)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.FinalState != StateFailRecord || drv.execCalled.Load() != 2 {
			t.Fatalf("expected page_wedged failure after 2 consecutive timeouts, got %+v calls=%d", res, drv.execCalled.Load())
		}
	})

	t.Run("hard_failure_short_circuits_soft_assertions", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
			},
		}
		ver := &mockVerifier{
			hardFn: func(a spec.Assertion) verifier.AssertionResult {
				return verifier.AssertionResult{AssertionID: a.ID, Kind: a.Kind, Mode: "hard", Verdict: verifier.VerdictFail}
			},
		}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond})
		s := baseSpec([]spec.Step{
			{
				ID: "s1", Order: 1, Intent: "Check", DriverTarget: "web", Action: "click",
				Assertions: []spec.Assertion{
					{ID: "h1", Mode: "hard", Kind: "text_equals", Expected: "ok"},
					{ID: "s1", Mode: "soft", Kind: "visual_judge", Expected: "pretty"},
				},
			},
		})

		res, err := r.Execute(context.Background(), s)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.FinalState != StateFailRecord || ver.softCalled.Load() != 0 {
			t.Fatalf("expected Hard fail to short-circuit Soft, got %+v softCalls=%d", res, ver.softCalled.Load())
		}
	})
}

type stubRecorder struct {
	started   bool
	before    int
	after     int
	finalized bool
}

func (s *stubRecorder) StartRun(context.Context, string, string) error { s.started = true; return nil }
func (s *stubRecorder) BeforeStep(context.Context, spec.Step)        { s.before++ }
func (s *stubRecorder) AfterStep(context.Context, spec.Step, bool)   { s.after++ }
func (s *stubRecorder) Finalize(context.Context, bool) (*evidence.Manifest, string, error) {
	s.finalized = true
	return &evidence.Manifest{SchemaVersion: evidence.SchemaVersionV1}, "/tmp/evidence.manifest.json", nil
}

func TestRunnerRecordsEvidenceLifecycle(t *testing.T) {
	drv := &mockDriver{
		execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
			return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
		},
	}
	rec := &stubRecorder{}
	r := NewDeterministicRunner(drv, &mockVerifier{}, Options{
		RetryBackoff:     time.Millisecond,
		EvidenceRecorder: rec,
	})
	s := baseSpec([]spec.Step{{ID: "s1", Order: 1, Intent: "Open", DriverTarget: "web", Action: "open"}})
	res, err := r.Execute(context.Background(), s)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !res.Passed || !rec.started || rec.before != 1 || rec.after != 1 || !rec.finalized || res.EvidenceManifestPath != "/tmp/evidence.manifest.json" {
		t.Fatalf("unexpected evidence lifecycle: res=%+v rec=%+v", res, rec)
	}
}

func TestRunnerSoftVerificationAndStrictSoftMode(t *testing.T) {
	specSoft := baseSpec([]spec.Step{
		{
			ID: "s1", Order: 1, Intent: "Verify checkout card", DriverTarget: "web", Action: "click",
			Assertions: []spec.Assertion{
				{ID: "soft_1", Mode: "soft", Kind: "semantic_match", Expected: "Summary card matches cart"},
			},
		},
	})

	drv := &mockDriver{
		execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
			return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
		},
	}

	t.Run("needs_review_non_strict_records_StateNeedsReview_and_forwards_snapshot", func(t *testing.T) {
		var seenEvidence string
		ver := &mockVerifier{}
		ver.softFn = func(a spec.Assertion) verifier.AssertionResult {
			return verifier.AssertionResult{
				AssertionID: a.ID,
				Kind:        a.Kind,
				Mode:        "soft",
				Verdict:     verifier.VerdictNeedsReview,
				JudgeRole:   "ROLE-04",
				Error:       "confidence 0.72 below threshold 0.80",
			}
		}
		captureVer := &capturingSoftVerifier{
			inner:    ver,
			onSoftEv: func(ev string) { seenEvidence = ev },
		}

		r := NewDeterministicRunner(drv, captureVer, Options{RetryBackoff: time.Millisecond, StrictSoft: false})
		res, err := r.Execute(context.Background(), specSoft)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.Passed || res.FinalState != StateNeedsReview || !res.NeedsReview {
			t.Fatalf("expected StateNeedsReview (Passed=false, NeedsReview=true), got %+v", res)
		}
		if seenEvidence != "snap-ok" {
			t.Fatalf("expected bounded snapshot forwarded to EvaluateSoft, got %q", seenEvidence)
		}
	})

	t.Run("needs_review_strict_soft_fails_step_with_FAIL_RECORD", func(t *testing.T) {
		ver := &mockVerifier{
			softFn: func(a spec.Assertion) verifier.AssertionResult {
				return verifier.AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "soft",
					Verdict:     verifier.VerdictNeedsReview,
					JudgeRole:   "ROLE-04",
					Error:       "confidence 0.72 below threshold 0.80",
				}
			},
		}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond, StrictSoft: true})
		res, err := r.Execute(context.Background(), specSoft)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.Passed || res.FinalState != StateFailRecord || res.ErrorCode != "ASY-ASSERT-SOFT" {
			t.Fatalf("expected FAIL_RECORD ASY-ASSERT-SOFT under StrictSoft, got %+v", res)
		}
	})

	t.Run("ai_judged_passes_run_and_marks_AIAssisted", func(t *testing.T) {
		conf := 0.93
		ver := &mockVerifier{
			softFn: func(a spec.Assertion) verifier.AssertionResult {
				return verifier.AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "soft",
					Verdict:     verifier.VerdictAIJudged,
					Confidence:  &conf,
					JudgeRole:   "ROLE-04",
					CostUSD:     0.0005,
				}
			},
		}
		r := NewDeterministicRunner(drv, ver, Options{RetryBackoff: time.Millisecond, StrictSoft: true})
		res, err := r.Execute(context.Background(), specSoft)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if !res.Passed || res.FinalState != StatePassRecord || !res.AIAssisted || res.LLMCalls != 1 || res.LLMCostUSD <= 0 {
			t.Fatalf("expected AI-assisted pass, got %+v", res)
		}
	})
}

type capturingSoftVerifier struct {
	inner    verifier.Verifier
	onSoftEv func(string)
}

func (c *capturingSoftVerifier) EvaluateHard(ctx context.Context, a spec.Assertion) (verifier.AssertionResult, error) {
	return c.inner.EvaluateHard(ctx, a)
}

func (c *capturingSoftVerifier) EvaluateSoft(ctx context.Context, a spec.Assertion, boundedEvidence string) (verifier.AssertionResult, error) {
	if c.onSoftEv != nil {
		c.onSoftEv(boundedEvidence)
	}
	return c.inner.EvaluateSoft(ctx, a, boundedEvidence)
}

func TestDeterministicRunnerHybridElectronExampleSpec(t *testing.T) {
	sp, err := spec.LoadFile(filepath.Join("..", "..", "examples", "hybrid-electron-export.assay.json"))
	if err != nil {
		t.Fatalf("LoadFile hybrid-electron example: %v", err)
	}

	deskDrv := driver.NewDesktopDriver(
		driver.WithDesktopAXPollInterval(time.Millisecond),
		driver.WithDesktopProbeTimeout(50*time.Millisecond),
		driver.WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "session start"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"session_id":"ex_hyb"}}`}, nil
			case strings.Contains(joined, "launch AcmeNotes --cdp"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"app":"AcmeNotes","cdp":{"port":55123}}}`}, nil
			case strings.Contains(joined, "list-windows"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"windows":[{"app":"AcmeNotes"}]}}`}, nil
			case strings.Contains(joined, "list-surfaces"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"surfaces":["window","sheet"]}}`}, nil
			case strings.Contains(joined, "snapshot") && strings.Contains(joined, "--surface sheet"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@f1","role":"textfield","name":"Save As:"},{"ref":"@b1","role":"button","name":"Save"}]}}`}, nil
			case strings.Contains(joined, "snapshot") && strings.Contains(joined, "--surface notification"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@n1","role":"statictext","name":"Exported invoice-test.pdf"}]}}`}, nil
			case strings.Contains(joined, "snapshot"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@w1","role":"window","name":"AcmeNotes"}]}}`}, nil
			case strings.Contains(joined, "trace show"):
				return driver.CommandOutput{Stdout: `{"ok":true,"data":{"events":[]}}`}, nil
			default:
				return driver.CommandOutput{Stdout: `{"ok":true}`}, nil
			}
		}),
	)

	webDrv := driver.NewBrowserDriver(
		driver.WithProbeTimeout(50*time.Millisecond),
		driver.WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "snapshot -i") {
				return driver.CommandOutput{Stdout: `{"success":true,"data":{"snapshot":"- button \"Export PDF\" [ref=e1]"}}`}, nil
			}
			return driver.CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}),
	)

	bridge := driver.NewHybridElectronBridge(deskDrv, webDrv)
	ver := verifier.NewHardVerifier(bridge, verifier.HardOptions{
		PollTimeout:  50 * time.Millisecond,
		PollInterval: 5 * time.Millisecond,
	})
	r := NewDeterministicRunner(bridge, ver, Options{RetryBackoff: time.Millisecond})

	res, err := r.Execute(context.Background(), sp)
	if err != nil {
		t.Fatalf("Execute hybrid example spec: %v", err)
	}
	if !res.Passed || res.FinalState != StatePassRecord || res.LLMCalls != 0 || res.StepsPassed != 4 || res.StepsTotal != 4 {
		t.Fatalf("expected deterministic hybrid example pass ($0 LLM), got %+v", res)
	}
}

func TestRunnerStopAtStepByIDAndNumberAndInvalid(t *testing.T) {
	steps := []spec.Step{
		{ID: "step_1", Order: 1, Intent: "Open", DriverTarget: "web", Action: "open"},
		{ID: "step_2", Order: 2, Intent: "Fill", DriverTarget: "web", Action: "fill"},
		{ID: "step_3", Order: 3, Intent: "Click", DriverTarget: "web", Action: "click"},
	}

	t.Run("stop_by_id", func(t *testing.T) {
		var executed []string
		drv := &mockDriver{
			execFn: func(_ context.Context, step spec.Step, _ int) (driver.ActionResult, error) {
				executed = append(executed, step.ID)
				return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
			},
		}
		r := NewDeterministicRunner(drv, &mockVerifier{}, Options{RetryBackoff: time.Millisecond, StopAtStep: "step_2"})
		res, err := r.Execute(context.Background(), baseSpec(steps))
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if !res.Passed || res.FinalState != StatePassRecord || res.StepsTotal != 2 || res.StepsPassed != 2 {
			t.Fatalf("expected 2-step pass, got %+v", res)
		}
		if len(executed) != 2 || executed[0] != "step_1" || executed[1] != "step_2" {
			t.Fatalf("expected steps [step_1 step_2], got %v", executed)
		}
	})

	t.Run("stop_by_1_based_number", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
			},
		}
		r := NewDeterministicRunner(drv, &mockVerifier{}, Options{RetryBackoff: time.Millisecond, StopAtStep: "2"})
		res, err := r.Execute(context.Background(), baseSpec(steps))
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if !res.Passed || res.StepsTotal != 2 || res.StepsPassed != 2 || drv.execCalled.Load() != 2 {
			t.Fatalf("expected 2 steps executed, got %+v (execCalled=%d)", res, drv.execCalled.Load())
		}
	})

	t.Run("unknown_step_aborts", func(t *testing.T) {
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{OK: true}, nil
			},
		}
		r := NewDeterministicRunner(drv, &mockVerifier{}, Options{RetryBackoff: time.Millisecond, StopAtStep: "step_missing"})
		res, err := r.Execute(context.Background(), baseSpec(steps))
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if res.Passed || res.FinalState != StateAborted || res.ErrorCode != "ASY-SCHEMA-001" {
			t.Fatalf("expected StateAborted/ASY-SCHEMA-001, got %+v", res)
		}
		if drv.execCalled.Load() != 0 {
			t.Fatalf("expected 0 steps executed on invalid StopAtStep, got %d", drv.execCalled.Load())
		}
	})
}

type visualSoftDriver struct {
	*mockDriver
}

func (v *visualSoftDriver) StartRecording(context.Context, string, bool) error { return nil }
func (v *visualSoftDriver) StopRecording(context.Context) error                { return nil }
func (v *visualSoftDriver) StartHAR(context.Context) error                     { return nil }
func (v *visualSoftDriver) StopHAR(_ context.Context, path string) error {
	return os.WriteFile(path, []byte(`{"log":{"entries":[]}}`), 0o600)
}
func (v *visualSoftDriver) CompactSnapshot(context.Context) (string, error)    { return "compact-snap", nil }
func (v *visualSoftDriver) DiffSnapshot(context.Context, string) (string, error) {
	return "", nil
}
func (v *visualSoftDriver) ElementBox(context.Context, spec.Target) (driver.Box, bool, error) {
	return driver.Box{}, false, nil
}
func (v *visualSoftDriver) ViewportScale(context.Context) (float64, error) { return 1.0, nil }
func (v *visualSoftDriver) Screenshot(_ context.Context, path string, _ bool) error {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 100, G: 180, B: 220, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func TestRunnerVisualSoftCapturesMaskedBeforeAndAfter(t *testing.T) {
	drv := &visualSoftDriver{
		mockDriver: &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
			},
		},
	}

	var seenEvidence string
	conf := 0.94
	ver := &capturingSoftVerifier{
		inner: &mockVerifier{
			softFn: func(a spec.Assertion) verifier.AssertionResult {
				return verifier.AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "soft",
					Verdict:     verifier.VerdictAIJudged,
					Confidence:  &conf,
					JudgeRole:   "ROLE-03",
					CostUSD:     0.001,
				}
			},
		},
		onSoftEv: func(ev string) { seenEvidence = ev },
	}

	r := NewDeterministicRunner(drv, ver, Options{
		RetryBackoff: time.Millisecond,
		EvidenceDir:  t.TempDir(),
	})
	sp := baseSpec([]spec.Step{{
		ID:           "s_vis",
		Order:        1,
		Intent:       "Verify checkout card layout",
		DriverTarget: "web",
		Action:       "click",
		Assertions: []spec.Assertion{
			{ID: "a_vis", Mode: "soft", Kind: "visual_judge", Expected: "Promo badge aligned"},
		},
	}})

	res, err := r.Execute(context.Background(), sp)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if !res.Passed || !res.AIAssisted {
		t.Fatalf("expected AI-assisted pass, got %+v", res)
	}

	var env map[string]any
	if err := json.Unmarshal([]byte(seenEvidence), &env); err != nil {
		t.Fatalf("expected JSON boundedEvidence with visual artifact paths, got %q (%v)", seenEvidence, err)
	}
	if verified, _ := env["redactionVerified"].(bool); !verified {
		t.Fatalf("expected redactionVerified=true, got %+v", env)
	}
	beforePath, _ := env["beforePath"].(string)
	afterPath, _ := env["afterPath"].(string)
	if beforePath == "" || afterPath == "" {
		t.Fatalf("expected both beforePath and afterPath, got %+v", env)
	}
	if _, err := os.Stat(beforePath); err != nil {
		t.Fatalf("expected before.png at %s: %v", beforePath, err)
	}
	if _, err := os.Stat(afterPath); err != nil {
		t.Fatalf("expected after.png at %s: %v", afterPath, err)
	}
}

type runnerModelSpy struct{}

func (runnerModelSpy) Name() string { return "runner-spy" }

func (runnerModelSpy) CompleteJSON(context.Context, model.RoleRequest) (model.ProviderResponse, error) {
	return model.ProviderResponse{
		Provider:  "runner-spy",
		Model:     "soft-judge-v1",
		TokensIn:  120,
		TokensOut: 20,
		Content:   `{"verdict":"PASS","confidence":0.95,"citedEvidenceIds":["snapshot_current"],"reasoning":"All visual elements aligned"}`,
	}, nil
}

func TestRunnerEmitsCorrelatedTraceSpans(t *testing.T) {
	t.Run("soft_ai_step_correlates_run_step_and_model_spans", func(t *testing.T) {
		mem := &telemetry.MemoryExporter{}
		tr, err := telemetry.NewTracer(telemetry.Options{Exporters: []telemetry.Exporter{mem}})
		if err != nil {
			t.Fatalf("NewTracer: %v", err)
		}
		router := model.NewRoleRouter(model.RouterOptions{
			Tracer: tr,
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleAssertionJudge: {runnerModelSpy{}},
			},
			PricingByProvider: map[string]model.Pricing{
				"runner-spy": {InputPer1M: 1.0, OutputPer1M: 2.0},
			},
		})
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{OK: true, MatchedBy: "primary"}, nil
			},
		}
		ver := verifier.NewHardVerifier(nil, verifier.HardOptions{Router: router})
		r := NewDeterministicRunner(drv, ver, Options{
			RunID:        "run_trace_1",
			RetryBackoff: time.Millisecond,
			Tracer:       tr,
		})
		sp := baseSpec([]spec.Step{{
			ID: "step_soft_1", Order: 1, Intent: "Verify welcome copy", DriverTarget: "web", Action: "open",
			Input: &spec.StepInput{URL: "http://127.0.0.1/"},
			Assertions: []spec.Assertion{
				{ID: "a_soft", Mode: "soft", Kind: "soft_semantic", Expected: "Welcome message clear"},
			},
		}})

		res, err := r.Execute(context.Background(), sp)
		if err != nil || !res.Passed {
			t.Fatalf("Execute failed: res=%+v err=%v", res, err)
		}
		if err := tr.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}

		spans := mem.Spans()
		if len(spans) != 3 {
			t.Fatalf("expected 3 correlated spans (run, step, model.invoke), got %d: %+v", len(spans), spans)
		}
		byName := map[string]telemetry.SpanRecord{}
		for _, s := range spans {
			byName[s.Name] = s
		}
		runSpan := byName["assay.run"]
		stepSpan := byName["assay.step"]
		modelSpan := byName["assay.model.invoke"]

		if runSpan.TraceID == "" || stepSpan.TraceID != runSpan.TraceID || modelSpan.TraceID != runSpan.TraceID {
			t.Fatalf("traceId mismatch: run=%q step=%q model=%q", runSpan.TraceID, stepSpan.TraceID, modelSpan.TraceID)
		}
		if stepSpan.ParentSpanID != runSpan.SpanID || modelSpan.ParentSpanID != stepSpan.SpanID {
			t.Fatalf("parentSpanId chain broken: run=%q stepParent=%q step=%q modelParent=%q",
				runSpan.SpanID, stepSpan.ParentSpanID, stepSpan.SpanID, modelSpan.ParentSpanID)
		}
		if runSpan.Attributes[telemetry.AttrRunID] != "run_trace_1" ||
			runSpan.Attributes[telemetry.AttrDriver] != "web" ||
			runSpan.Attributes[telemetry.AttrAIInvoked] != true {
			t.Fatalf("unexpected run span attrs: %+v", runSpan.Attributes)
		}
		if stepSpan.Attributes[telemetry.AttrStepID] != "step_soft_1" ||
			stepSpan.Attributes[telemetry.AttrAIInvoked] != true {
			t.Fatalf("unexpected step span attrs: %+v", stepSpan.Attributes)
		}
	})

	t.Run("hard_only_pass_marks_ai_invoked_false_and_zero_model_spans", func(t *testing.T) {
		mem := &telemetry.MemoryExporter{}
		tr, err := telemetry.NewTracer(telemetry.Options{Exporters: []telemetry.Exporter{mem}})
		if err != nil {
			t.Fatalf("NewTracer: %v", err)
		}
		drv := &mockDriver{
			execFn: func(_ context.Context, _ spec.Step, _ int) (driver.ActionResult, error) {
				return driver.ActionResult{OK: true}, nil
			},
		}
		r := NewDeterministicRunner(drv, &mockVerifier{}, Options{
			RunID:        "run_hard_only",
			RetryBackoff: time.Millisecond,
			Tracer:       tr,
		})
		sp := baseSpec([]spec.Step{{
			ID: "step_hard", Order: 1, Intent: "Open page", DriverTarget: "web", Action: "open",
			Input:      &spec.StepInput{URL: "http://127.0.0.1/"},
			Assertions: []spec.Assertion{{ID: "a1", Mode: "hard", Kind: "url_matches", Expected: "**/"}},
		}})

		res, err := r.Execute(context.Background(), sp)
		if err != nil || !res.Passed {
			t.Fatalf("Execute failed: res=%+v err=%v", res, err)
		}
		_ = tr.Shutdown(context.Background())

		for _, spRec := range mem.Spans() {
			if spRec.Name == "assay.model.invoke" {
				t.Fatalf("expected zero model spans on hard-only run, got %+v", spRec)
			}
			if spRec.Attributes[telemetry.AttrAIInvoked] != false {
				t.Fatalf("expected ai_invoked=false on %s, got %+v", spRec.Name, spRec.Attributes)
			}
		}
	})
}
