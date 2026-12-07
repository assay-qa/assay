package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/telemetry"
	"github.com/assay-qa/assay/internal/verifier"
)

const (
	defaultStepTimeout   = 25 * time.Second
	defaultProbeTimeout  = 2 * time.Second
	defaultRetryBackoff  = 250 * time.Millisecond
	defaultMaxStepRetry  = 2
	consecutiveWedgedCap = 2
)

// EvidenceRecorder captures scrubbed Evidence Bundles during a runner execution.
type EvidenceRecorder interface {
	StartRun(ctx context.Context, runID, testID string) error
	BeforeStep(ctx context.Context, step spec.Step)
	AfterStep(ctx context.Context, step spec.Step, passed bool)
	Finalize(ctx context.Context, passed bool) (*evidence.Manifest, string, error)
}

type visualArtifactCapturer interface {
	CaptureVisualSoftArtifacts(ctx context.Context, step spec.Step) (beforePath, afterPath string, redactionVerified bool)
}

// Options configures a DeterministicRunner execution.
type Options struct {
	RunID            string
	SessionID        string
	SpecFile         string
	Env              string
	BaseURL          string
	AllowedDomains   []string
	ActionPolicy     *driver.ActionPolicy
	AuthStatePath    string
	BrowserProfile   string
	AuthMode         string
	Headed           bool
	SkipSoft         bool
	StrictSoft       bool
	EvidenceDir      string
	EvidenceRecorder EvidenceRecorder
	DefaultTimeout   time.Duration
	ProbeTimeout     time.Duration
	RetryBackoff     time.Duration
	StopAtStep       string
	Tracer           *telemetry.Tracer
}

// DeterministicRunner executes assay.test.v1 specs using the TSD-MOD-04 state machine ($0 LLM on Hard passes).
type DeterministicRunner struct {
	driver   driver.Driver
	verifier verifier.Verifier
	opts     Options
}

// NewDeterministicRunner constructs a runner wired to a driver and verifier.
func NewDeterministicRunner(drv driver.Driver, ver verifier.Verifier, opts Options) *DeterministicRunner {
	if opts.DefaultTimeout <= 0 {
		opts.DefaultTimeout = defaultStepTimeout
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = defaultProbeTimeout
	}
	if opts.RetryBackoff <= 0 {
		opts.RetryBackoff = defaultRetryBackoff
	}
	return &DeterministicRunner{
		driver:   drv,
		verifier: ver,
		opts:     opts,
	}
}

// Execute runs spec s through INIT_SESSION -> OBSERVE -> ACT -> VERIFY_DELIVERY -> [OBSERVE_RECOVERY] -> VERIFY_HARD -> [JUDGE_SOFT].
func (r *DeterministicRunner) Execute(ctx context.Context, s *spec.TestSpec) (out RunResult, retErr error) {
	started := time.Now()
	runID := r.opts.RunID
	if runID == "" {
		runID = fmt.Sprintf("run_%d", started.UnixNano())
	}
	sessionID := r.opts.SessionID
	if sessionID == "" {
		sessionID = fmt.Sprintf("assay_%d", started.UnixNano())
	}

	out = RunResult{
		RunID:      runID,
		SpecFile:   r.opts.SpecFile,
		SessionID:  sessionID,
		FinalState: StateInitSession,
	}
	if s != nil {
		out.TestID = s.ID
		out.StepsTotal = len(s.Steps)
	}

	if r.opts.Tracer.Enabled() {
		drvName := ""
		if s != nil && s.Driver != "" {
			drvName = s.Driver
		} else if r.driver != nil {
			drvName = string(r.driver.Target())
		}
		var runSpan *telemetry.Span
		ctx, runSpan = r.opts.Tracer.StartSpan(ctx, "assay.run", map[string]any{
			telemetry.AttrRunID:  runID,
			telemetry.AttrTestID: out.TestID,
			telemetry.AttrDriver: drvName,
		})
		defer func() {
			runSpan.SetAttributes(map[string]any{
				telemetry.AttrAIInvoked:  out.LLMCalls > 0 || out.AIAssisted,
				telemetry.AttrCostUSD:    out.LLMCostUSD,
				telemetry.AttrFinalState: string(out.FinalState),
			})
			if out.ErrorCode != "" {
				runSpan.SetAttribute(telemetry.AttrErrorCode, out.ErrorCode)
			}
			if out.Passed && retErr == nil {
				runSpan.SetStatus(telemetry.StatusOK, "")
			} else {
				msg := out.Error
				if msg == "" && retErr != nil {
					msg = retErr.Error()
				}
				runSpan.SetStatus(telemetry.StatusError, msg)
			}
			runSpan.End()
		}()
	}

	if r.driver == nil || r.verifier == nil {
		out.FinalState = StateAborted
		out.ErrorCode = "ASY-DRV-INFRA"
		out.Error = "runner requires non-nil driver and verifier"
		out.DurationMS = time.Since(started).Milliseconds()
		return out, fmt.Errorf("%s", out.Error)
	}

	if verrs := spec.Validate(s); len(verrs) > 0 {
		out.FinalState = StateAborted
		out.ErrorCode = "ASY-SCHEMA-001"
		out.Error = verrs[0].Error()
		out.DurationMS = time.Since(started).Milliseconds()
		return out, nil
	}

	multiDrv, isMulti := r.driver.(driver.MultiTargetDriver)
	for _, st := range s.Steps {
		compatible := st.DriverTarget == string(r.driver.Target())
		if isMulti {
			compatible = multiDrv.SupportsTarget(driver.Target(st.DriverTarget))
		}
		if !compatible {
			out.FinalState = StateAborted
			out.ErrorCode = "ASY-DRV-POLICY"
			out.Error = fmt.Sprintf("step %s targets %q, incompatible with %q driver", st.ID, st.DriverTarget, r.driver.Target())
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}
	}

	baseURL := strings.TrimSpace(r.opts.BaseURL)
	if baseURL == "" && s.Environment != nil && s.Environment.BaseURLVar != "" {
		baseURL = strings.TrimSpace(os.Getenv(s.Environment.BaseURLVar))
	}

	effectiveAllowedDomains := driver.NormalizeAllowedDomains(r.opts.AllowedDomains)
	if len(effectiveAllowedDomains) == 0 && s.Environment != nil {
		effectiveAllowedDomains = driver.NormalizeAllowedDomains(s.Environment.AllowedDomains)
	}
	effectivePolicy := r.opts.ActionPolicy
	if driver.IsProductionEnv(r.opts.Env) {
		if s.Metadata == nil || !s.Metadata.ReadOnlySafe {
			out.FinalState = StateAborted
			out.ErrorCode = driver.ErrCodeDriverPolicy
			out.Error = fmt.Sprintf("spec %s cannot run in production without metadata.readOnlySafe=true", s.ID)
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}
		if len(effectiveAllowedDomains) == 0 {
			out.FinalState = StateAborted
			out.ErrorCode = driver.ErrCodeDriverPolicy
			out.Error = "--env production requires a non-empty --allowed-domains allowlist"
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}
		if effectivePolicy == nil {
			effectivePolicy = driver.ProductionReadOnlyPolicy()
		}
	}

	if cfgDrv, ok := r.driver.(driver.ConfigurableSessionDriver); ok {
		cfg := driver.SessionConfig{
			Env:            r.opts.Env,
			BaseURL:        baseURL,
			AllowedDomains: effectiveAllowedDomains,
			ActionPolicy:   effectivePolicy,
			AuthStatePath:  strings.TrimSpace(r.opts.AuthStatePath),
			BrowserProfile: strings.TrimSpace(r.opts.BrowserProfile),
			AuthMode:       strings.TrimSpace(r.opts.AuthMode),
			Headed:         r.opts.Headed,
			DefaultTimeout: r.opts.DefaultTimeout,
			ProbeTimeout:   r.opts.ProbeTimeout,
		}
		if s.Budget != nil && s.Budget.TimeoutMS > 0 {
			cfg.DefaultTimeout = time.Duration(s.Budget.TimeoutMS) * time.Millisecond
		}
		if s.Environment != nil {
			cfg.AuthProfile = s.Environment.AuthProfile
			if cfg.AuthStatePath == "" {
				cfg.AuthStatePath = strings.TrimSpace(s.Environment.AuthStatePath)
			}
			if cfg.AuthMode == "" {
				cfg.AuthMode = strings.TrimSpace(s.Environment.AuthMode)
			}
			cfg.AppName = s.Environment.AppName
			cfg.DesktopArgs = append([]string(nil), s.Environment.DesktopArgs...)
			cfg.CleanupCloseApp = s.Environment.CleanupCloseApp
			cfg.NetworkMocks = s.Environment.NetworkMocks
		}
		for _, st := range s.Steps {
			if strings.EqualFold(strings.TrimSpace(st.Action), "auth_login") {
				cfg.DeferAuthLoginToStep = true
				break
			}
		}
		authRes, authErr := driver.ResolveSessionAuth(cfg)
		if authErr != nil {
			out.FinalState = StateAborted
			out.ErrorCode = authErr.Code
			out.Error = authErr.Error()
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}
		if authRes.Strategy != "" && authRes.Strategy != driver.AuthStrategyNone {
			out.AuthStrategy = string(authRes.Strategy)
		}
		out.AuthGuidance = authRes.Guidance
		cfgDrv.ConfigureSession(cfg)
	}

	if err := r.driver.OpenSession(ctx, sessionID); err != nil {
		out.FinalState = StateAborted
		out.ErrorCode = "ASY-DRV-INFRA"
		var polErr *driver.PolicyError
		if errors.As(err, &polErr) {
			out.ErrorCode = driver.ErrCodeDriverPolicy
		}
		out.Error = err.Error()
		out.DurationMS = time.Since(started).Milliseconds()
		return out, nil
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.driver.CloseSession(closeCtx, sessionID)
	}()

	rec := r.resolveEvidenceRecorder()
	if rec != nil {
		if err := rec.StartRun(ctx, runID, s.ID); err != nil {
			out.FinalState = StateAborted
			out.ErrorCode = "ASY-DRV-INFRA"
			out.Error = fmt.Sprintf("start evidence collector: %v", err)
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}
		defer func() {
			finCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_, manifestPath, fErr := rec.Finalize(finCtx, out.Passed)
			if fErr != nil {
				out.Passed = false
				if out.FinalState == StatePassRecord {
					out.FinalState = StateFailRecord
				}
				if out.ErrorCode == "" {
					out.ErrorCode = evidence.ErrCodeRedaction
				}
				if out.Error == "" {
					out.Error = fErr.Error()
				}
			} else if manifestPath != "" {
				out.EvidenceManifestPath = manifestPath
			}
		}()
	}

	stepsToRun, stepErr := resolveStepsUntil(s.Steps, r.opts.StopAtStep)
	if stepErr != nil {
		out.FinalState = StateAborted
		out.ErrorCode = "ASY-SCHEMA-001"
		out.Error = stepErr.Error()
		out.DurationMS = time.Since(started).Milliseconds()
		return out, nil
	}
	out.StepsTotal = len(stepsToRun)

	maxRetries := defaultMaxStepRetry
	if s.Budget != nil {
		maxRetries = s.Budget.MaxStepRetries
	}

	consecutiveTimeouts := 0
	anyNeedsReview := false
	firstReviewError := ""
	for _, step := range stepsToRun {
		if rec != nil {
			rec.BeforeStep(ctx, step)
		}
		stepRes, nextState, err := r.executeOneStep(ctx, runID, s, step, maxRetries, &consecutiveTimeouts, rec)
		if rec != nil {
			rec.AfterStep(ctx, step, stepRes.Passed && !stepRes.NeedsReview && err == nil)
		}
		out.Steps = append(out.Steps, stepRes)
		for _, aRes := range stepRes.Assertions {
			if aRes.Mode == "soft" {
				if aRes.Verdict == verifier.VerdictAIJudged {
					out.AIAssisted = true
				}
				if aRes.CostUSD > 0 || aRes.Verdict == verifier.VerdictAIJudged || aRes.JudgeRole != "" {
					out.LLMCalls++
					out.LLMCostUSD += aRes.CostUSD
				}
			}
		}

		if err != nil {
			out.FinalState = StateAborted
			out.ErrorCode = stepRes.ErrorCode
			if out.ErrorCode == "" {
				out.ErrorCode = "ASY-DRV-INFRA"
			}
			out.Error = err.Error()
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}

		if nextState == StateNeedsReview && !r.opts.StrictSoft {
			anyNeedsReview = true
			if firstReviewError == "" {
				firstReviewError = stepRes.Error
			}
			continue
		}

		if !stepRes.Passed {
			if nextState == StateAborted {
				out.FinalState = StateAborted
			} else {
				out.FinalState = StateFailRecord
			}
			out.ErrorCode = stepRes.ErrorCode
			out.Error = stepRes.Error
			out.DurationMS = time.Since(started).Milliseconds()
			return out, nil
		}

		out.StepsPassed++
	}

	if anyNeedsReview {
		out.FinalState = StateNeedsReview
		out.Passed = false
		out.NeedsReview = true
		out.ErrorCode = "ASY-ASSERT-SOFT"
		if firstReviewError != "" {
			out.Error = firstReviewError
		} else {
			out.Error = "one or more soft assertions returned NEEDS_REVIEW"
		}
		out.DurationMS = time.Since(started).Milliseconds()
		return out, nil
	}

	out.FinalState = StatePassRecord
	out.Passed = true
	out.DurationMS = time.Since(started).Milliseconds()
	return out, nil
}

func (r *DeterministicRunner) resolveEvidenceRecorder() EvidenceRecorder {
	if r.opts.EvidenceRecorder != nil {
		return r.opts.EvidenceRecorder
	}
	if strings.TrimSpace(r.opts.EvidenceDir) == "" {
		return nil
	}
	capDrv, _ := r.driver.(evidence.CaptureDriver)
	deskCap, _ := r.driver.(evidence.DesktopCaptureDriver)
	probe, _ := r.driver.(driver.WebProbe)
	return evidence.NewCollector(evidence.CollectorOptions{
		BaseDir:       r.opts.EvidenceDir,
		Driver:        capDrv,
		DesktopDriver: deskCap,
		Probe:         probe,
	})
}

func (r *DeterministicRunner) executeOneStep(
	ctx context.Context,
	runID string,
	s *spec.TestSpec,
	step spec.Step,
	maxRetries int,
	consecutiveTimeouts *int,
	rec EvidenceRecorder,
) (stepRes StepResult, finalStepState State, retErr error) {
	t0 := time.Now()
	stepRes = StepResult{
		StepID: step.ID,
		Order:  step.Order,
		Intent: step.Intent,
		Action: step.Action,
		State:  StateObserve,
	}

	if r.opts.Tracer.Enabled() {
		var stepSpan *telemetry.Span
		ctx, stepSpan = r.opts.Tracer.StartSpan(ctx, "assay.step", map[string]any{
			telemetry.AttrRunID:  runID,
			telemetry.AttrTestID: s.ID,
			telemetry.AttrStepID: step.ID,
			telemetry.AttrDriver: step.DriverTarget,
		})
		defer func() {
			aiInvoked := false
			stepCost := 0.0
			for _, aRes := range stepRes.Assertions {
				if aRes.Mode == "soft" && (aRes.CostUSD > 0 || aRes.Verdict == verifier.VerdictAIJudged || aRes.JudgeRole != "") {
					aiInvoked = true
					stepCost += aRes.CostUSD
				}
			}
			stepSpan.SetAttributes(map[string]any{
				telemetry.AttrAIInvoked:  aiInvoked,
				telemetry.AttrCostUSD:    stepCost,
				telemetry.AttrRetryCount: stepRes.RetriesUsed,
				telemetry.AttrFinalState: string(finalStepState),
			})
			if stepRes.ErrorCode != "" {
				stepSpan.SetAttribute(telemetry.AttrErrorCode, stepRes.ErrorCode)
			}
			if stepRes.Passed && retErr == nil {
				stepSpan.SetStatus(telemetry.StatusOK, "")
			} else {
				msg := stepRes.Error
				if msg == "" && retErr != nil {
					msg = retErr.Error()
				}
				stepSpan.SetStatus(telemetry.StatusError, msg)
			}
			stepSpan.End()
		}()
	}

	stepTimeout := r.opts.DefaultTimeout
	if s.Budget != nil && s.Budget.TimeoutMS > 0 {
		stepTimeout = time.Duration(s.Budget.TimeoutMS) * time.Millisecond
	}
	if step.TimeoutMS > 0 {
		stepTimeout = time.Duration(step.TimeoutMS) * time.Millisecond
	}

	hardAssertions, softAssertions := splitAssertions(step.Assertions)
	recovered := false

	for {
		stepRes.State = StateAct
		actCtx, cancel := context.WithTimeout(ctx, stepTimeout)
		actRes, err := r.driver.ExecuteStep(actCtx, step)
		cancel()

		if err != nil {
			stepRes.State = StateAborted
			stepRes.ErrorCode = "ASY-DRV-INFRA"
			stepRes.Error = err.Error()
			stepRes.DurationMS = time.Since(t0).Milliseconds()
			return stepRes, StateAborted, err
		}

		stepRes.State = StateVerifyDelivery
		if actRes.MatchedBy != "" {
			stepRes.MatchedBy = actRes.MatchedBy
		}

		if actRes.OK {
			*consecutiveTimeouts = 0
			break
		}

		if actRes.ErrorCode == "ASY-DRV-POLICY" {
			stepRes.State = StateAborted
			stepRes.ErrorCode = actRes.ErrorCode
			stepRes.Error = actRes.ErrorMsg
			stepRes.DurationMS = time.Since(t0).Milliseconds()
			return stepRes, StateAborted, nil
		}

		if actRes.ErrorCode == "ASY-DRV-TIMEOUT" {
			*consecutiveTimeouts++
			if *consecutiveTimeouts >= consecutiveWedgedCap {
				stepRes.State = StateFailRecord
				stepRes.ErrorCode = "ASY-DRV-TIMEOUT"
				stepRes.Error = fmt.Sprintf("page_wedged: %d consecutive driver timeouts (%s)", *consecutiveTimeouts, actRes.ErrorMsg)
				stepRes.DurationMS = time.Since(t0).Milliseconds()
				return stepRes, StateFailRecord, nil
			}
		} else {
			*consecutiveTimeouts = 0
		}

		// ADR-005: never blind-retry when outcome is unknown or retry is unsafe/unknown.
		if actRes.Disposition.OutcomeUnknown || actRes.Disposition.Retry == driver.RetryUnsafe || actRes.Disposition.Retry == driver.RetryUnknown {
			stepRes.State = StateObserveRecovery
			_, _ = r.driver.Snapshot(ctx)

			if len(hardAssertions) > 0 {
				aResults, hardOK, evalErr := r.evaluateHardAssertions(ctx, hardAssertions)
				stepRes.Assertions = append(stepRes.Assertions, aResults...)
				if evalErr == nil && hardOK {
					recovered = true
					break
				}
			}

			stepRes.State = StateFailRecord
			stepRes.ErrorCode = actRes.ErrorCode
			if stepRes.ErrorCode == "" {
				stepRes.ErrorCode = "ASY-DRV-TIMEOUT"
			}
			stepRes.Error = fmt.Sprintf("observe_recovery failed without blind retry: %s", actRes.ErrorMsg)
			stepRes.DurationMS = time.Since(t0).Milliseconds()
			return stepRes, StateFailRecord, nil
		}

		if driver.IsSafeToAutoRetry(actRes.Disposition) && stepRes.RetriesUsed < maxRetries {
			stepRes.RetriesUsed++
			if sleepErr := sleepCtx(ctx, r.opts.RetryBackoff); sleepErr != nil {
				stepRes.State = StateAborted
				stepRes.ErrorCode = "ASY-DRV-TIMEOUT"
				stepRes.Error = sleepErr.Error()
				stepRes.DurationMS = time.Since(t0).Milliseconds()
				return stepRes, StateAborted, sleepErr
			}
			stepRes.State = StateObserve
			_, _ = r.driver.Snapshot(ctx)
			continue
		}

		stepRes.State = StateFailRecord
		stepRes.ErrorCode = actRes.ErrorCode
		stepRes.Error = actRes.ErrorMsg
		stepRes.DurationMS = time.Since(t0).Milliseconds()
		return stepRes, StateFailRecord, nil
	}

	if !recovered && len(hardAssertions) > 0 {
		stepRes.State = StateVerifyHard
		aResults, hardOK, evalErr := r.evaluateHardAssertions(ctx, hardAssertions)
		stepRes.Assertions = append(stepRes.Assertions, aResults...)
		if evalErr != nil {
			stepRes.State = StateFailRecord
			stepRes.ErrorCode = "ASY-VERIFY-HARD"
			stepRes.Error = evalErr.Error()
			stepRes.DurationMS = time.Since(t0).Milliseconds()
			return stepRes, StateFailRecord, nil
		}
		if !hardOK {
			stepRes.State = StateFailRecord
			stepRes.ErrorCode = "ASY-ASSERT-FAIL"
			stepRes.Error = firstFailedAssertionError(aResults)
			stepRes.DurationMS = time.Since(t0).Milliseconds()
			return stepRes, StateFailRecord, nil
		}
	}

	if len(softAssertions) > 0 && !r.opts.SkipSoft {
		stepRes.State = StateJudgeSoft
		boundedSnap, _ := r.driver.Snapshot(ctx)
		boundedEvidence := boundedSnap
		if capturer, ok := rec.(visualArtifactCapturer); ok && hasVisualSoftAssertion(softAssertions) {
			if beforePath, afterPath, verified := capturer.CaptureVisualSoftArtifacts(ctx, step); verified && (beforePath != "" || afterPath != "") {
				envMap := map[string]any{
					"snapshot_current":  boundedSnap,
					"redactionVerified": verified,
				}
				if beforePath != "" {
					envMap["beforePath"] = beforePath
				}
				if afterPath != "" {
					envMap["afterPath"] = afterPath
				}
				if raw, mErr := json.Marshal(envMap); mErr == nil {
					boundedEvidence = string(raw)
				}
			}
		}
		stepNeedsReview := false
		firstReviewErr := ""

		for _, sa := range softAssertions {
			aRes, evalErr := r.verifier.EvaluateSoft(ctx, sa, boundedEvidence)
			stepRes.Assertions = append(stepRes.Assertions, aRes)
			if evalErr != nil {
				stepRes.State = StateFailRecord
				stepRes.ErrorCode = "ASY-ASSERT-SOFT"
				stepRes.Error = evalErr.Error()
				stepRes.DurationMS = time.Since(t0).Milliseconds()
				return stepRes, StateFailRecord, nil
			}

			switch aRes.Verdict {
			case verifier.VerdictPass, verifier.VerdictAIJudged:
				continue
			case verifier.VerdictNeedsReview:
				msg := aRes.Error
				if msg == "" {
					msg = fmt.Sprintf("soft assertion %s returned NEEDS_REVIEW", sa.ID)
				}
				if r.opts.StrictSoft {
					stepRes.NeedsReview = true
					stepRes.State = StateFailRecord
					stepRes.ErrorCode = "ASY-ASSERT-SOFT"
					stepRes.Error = msg
					stepRes.DurationMS = time.Since(t0).Milliseconds()
					return stepRes, StateFailRecord, nil
				}
				stepNeedsReview = true
				if firstReviewErr == "" {
					firstReviewErr = msg
				}
			default:
				stepRes.State = StateFailRecord
				stepRes.ErrorCode = "ASY-ASSERT-SOFT"
				if aRes.Error != "" {
					stepRes.Error = aRes.Error
				} else {
					stepRes.Error = fmt.Sprintf("soft assertion %s returned %s", sa.ID, aRes.Verdict)
				}
				stepRes.DurationMS = time.Since(t0).Milliseconds()
				return stepRes, StateFailRecord, nil
			}
		}

		if stepNeedsReview {
			stepRes.NeedsReview = true
			stepRes.State = StateNeedsReview
			stepRes.ErrorCode = "ASY-ASSERT-SOFT"
			stepRes.Error = firstReviewErr
			stepRes.DurationMS = time.Since(t0).Milliseconds()
			return stepRes, StateNeedsReview, nil
		}
	}

	stepRes.Passed = true
	stepRes.State = StatePassRecord
	stepRes.DurationMS = time.Since(t0).Milliseconds()
	return stepRes, StatePassRecord, nil
}

func (r *DeterministicRunner) evaluateHardAssertions(ctx context.Context, assertions []spec.Assertion) ([]verifier.AssertionResult, bool, error) {
	results := make([]verifier.AssertionResult, 0, len(assertions))
	for _, a := range assertions {
		res, err := r.verifier.EvaluateHard(ctx, a)
		results = append(results, res)
		if err != nil {
			return results, false, err
		}
		if res.Verdict != verifier.VerdictPass {
			return results, false, nil
		}
	}
	return results, true, nil
}

func splitAssertions(all []spec.Assertion) (hard []spec.Assertion, soft []spec.Assertion) {
	for _, a := range all {
		if a.Mode == "soft" {
			soft = append(soft, a)
		} else {
			hard = append(hard, a)
		}
	}
	return hard, soft
}

func hasVisualSoftAssertion(assertions []spec.Assertion) bool {
	for _, a := range assertions {
		switch strings.ToLower(strings.TrimSpace(a.Kind)) {
		case "visual_judge", "visual_diff", "soft_visual", "layout_check", "composite_soft", "visual_and_semantic", "soft_composite":
			return true
		}
	}
	return false
}

func firstFailedAssertionError(results []verifier.AssertionResult) string {
	for _, r := range results {
		if r.Verdict != verifier.VerdictPass {
			if r.Error != "" {
				return fmt.Sprintf("assertion %s (%s) failed: %s", r.AssertionID, r.Kind, r.Error)
			}
			return fmt.Sprintf("assertion %s (%s) failed: expected=%q actual=%q", r.AssertionID, r.Kind, r.Expected, r.Actual)
		}
	}
	return "hard assertion failed"
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func resolveStepsUntil(steps []spec.Step, stopAt string) ([]spec.Step, error) {
	trimmed := strings.TrimSpace(stopAt)
	if trimmed == "" {
		return steps, nil
	}
	for i, st := range steps {
		if st.ID == trimmed {
			return steps[:i+1], nil
		}
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 {
		for i, st := range steps {
			if st.Order == n {
				return steps[:i+1], nil
			}
		}
		if n <= len(steps) {
			return steps[:n], nil
		}
	}
	return nil, fmt.Errorf("step target %q not found in spec (steps=%d)", trimmed, len(steps))
}
