package verifier

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/spec"
)

const (
	defaultPollTimeout  = 4 * time.Second
	defaultPollInterval = 100 * time.Millisecond
	defaultURLWait      = 6 * time.Second
)

// HardOptions configures polling behavior for Hard deterministic assertions.
type HardOptions struct {
	PollTimeout  time.Duration
	PollInterval time.Duration
	URLWait      time.Duration
}

// HardVerifier evaluates deterministic Hard assertions against a driver.WebProbe at $0 LLM cost (TSD-MOD-06).
type HardVerifier struct {
	probe driver.WebProbe
	opts  HardOptions
}

// NewHardVerifier constructs a deterministic HardVerifier backed by probe.
func NewHardVerifier(probe driver.WebProbe, opts HardOptions) *HardVerifier {
	if opts.PollTimeout <= 0 {
		opts.PollTimeout = defaultPollTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	if opts.URLWait <= 0 {
		opts.URLWait = defaultURLWait
	}
	return &HardVerifier{probe: probe, opts: opts}
}

// EvaluateHard evaluates a single Hard assertion deterministically ($0 LLM).
func (v *HardVerifier) EvaluateHard(ctx context.Context, a spec.Assertion) (AssertionResult, error) {
	t0 := time.Now()
	if v.probe == nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       "hard verifier requires a WebProbe",
			DurationMS:  time.Since(t0).Milliseconds(),
		}, fmt.Errorf("hard verifier probe is nil")
	}

	switch a.Kind {
	case "url_matches":
		return v.evalURLMatches(ctx, a, t0)
	case "text_equals", "text_contains":
		return v.evalText(ctx, a, t0)
	case "visible", "hidden":
		return v.evalVisibility(ctx, a, t0)
	case "network_status":
		return v.evalNetworkStatus(ctx, a, t0)
	case "console_zero_errors":
		return v.evalConsoleZeroErrors(ctx, a, t0)
	case "page_zero_errors":
		return v.evalPageZeroErrors(ctx, a, t0)
	default:
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("unsupported hard assertion kind %q", a.Kind),
			DurationMS:  time.Since(t0).Milliseconds(),
		}, fmt.Errorf("unsupported hard assertion kind %q", a.Kind)
	}
}

// EvaluateSoft never silently passes when no Model SPI judge is attached.
func (v *HardVerifier) EvaluateSoft(_ context.Context, a spec.Assertion, _ string) (AssertionResult, error) {
	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "soft",
		Verdict:     VerdictNeedsReview,
		Expected:    formatExpected(a.Expected),
		Error:       "soft assertion requires Model SPI judge (never silent PASS)",
		CostUSD:     0,
	}, nil
}

func (v *HardVerifier) evalURLMatches(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	pattern := formatExpected(a.Expected)
	actualURL, waitMatched, err := v.probe.WaitForURL(ctx, pattern, v.opts.URLWait)
	if err != nil && actualURL == "" {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    pattern,
			Error:       err.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	passed := MatchGlob(pattern, actualURL) || (waitMatched && actualURL == "")
	verdict := VerdictFail
	if passed {
		verdict = VerdictPass
	}
	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     verdict,
		Actual:      actualURL,
		Expected:    pattern,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func (v *HardVerifier) evalText(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	if a.Target == nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (%s) requires target", a.ID, a.Kind),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	want := formatExpected(a.Expected)
	deadline := time.Now().Add(v.opts.PollTimeout)
	var actual string
	var lastErr error

	for {
		txt, err := v.probe.ElementText(ctx, *a.Target)
		if err == nil {
			actual = strings.TrimSpace(txt)
			lastErr = nil
			matched := false
			if a.Kind == "text_equals" {
				matched = actual == want
			} else {
				matched = strings.Contains(actual, want)
			}
			if matched {
				return AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "hard",
					Verdict:     VerdictPass,
					Actual:      actual,
					Expected:    want,
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			}
		} else {
			lastErr = err
		}

		if time.Now().After(deadline) {
			break
		}
		if err := sleepWithContext(ctx, v.opts.PollInterval); err != nil {
			lastErr = err
			break
		}
	}

	res := AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     VerdictFail,
		Actual:      actual,
		Expected:    want,
		DurationMS:  time.Since(started).Milliseconds(),
	}
	if lastErr != nil {
		res.Error = lastErr.Error()
	}
	return res, nil
}

func (v *HardVerifier) evalVisibility(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	if a.Target == nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (%s) requires target", a.ID, a.Kind),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	wantVisible := a.Kind == "visible"
	if b, ok := parseBool(a.Expected); ok {
		if a.Kind == "visible" {
			wantVisible = b
		} else {
			wantVisible = !b
		}
	}

	deadline := time.Now().Add(v.opts.PollTimeout)
	actual := false
	var lastErr error

	for {
		vis, err := v.probe.ElementVisible(ctx, *a.Target)
		if err == nil {
			actual = vis
			lastErr = nil
			if actual == wantVisible {
				return AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "hard",
					Verdict:     VerdictPass,
					Actual:      strconv.FormatBool(actual),
					Expected:    strconv.FormatBool(wantVisible),
					DurationMS:  time.Since(started).Milliseconds(),
				}, nil
			}
		} else {
			lastErr = err
			if !wantVisible {
				// Element absent in DOM satisfies hidden check if probe reports not found.
				actual = false
			}
		}

		if time.Now().After(deadline) {
			break
		}
		if err := sleepWithContext(ctx, v.opts.PollInterval); err != nil {
			lastErr = err
			break
		}
	}

	res := AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     VerdictFail,
		Actual:      strconv.FormatBool(actual),
		Expected:    strconv.FormatBool(wantVisible),
		DurationMS:  time.Since(started).Milliseconds(),
	}
	if lastErr != nil {
		res.Error = lastErr.Error()
	}
	return res, nil
}

func (v *HardVerifier) evalNetworkStatus(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	wantStatus, ok := parseInt(a.Expected)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    formatExpected(a.Expected),
			Error:       fmt.Sprintf("network_status expected integer status, got %v", a.Expected),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	method := strings.ToUpper(strings.TrimSpace(a.Method))
	deadline := time.Now().Add(v.opts.PollTimeout)
	var observedStatuses []int
	var lastErr error

	for {
		reqs, err := v.probe.NetworkRequests(ctx, a.URLFilter, method)
		if err == nil {
			lastErr = nil
			observedStatuses = observedStatuses[:0]
			for _, req := range reqs {
				if req.Status != nil {
					observedStatuses = append(observedStatuses, *req.Status)
					if *req.Status == wantStatus {
						return AssertionResult{
							AssertionID: a.ID,
							Kind:        a.Kind,
							Mode:        "hard",
							Verdict:     VerdictPass,
							Actual:      formatIntSlice(observedStatuses),
							Expected:    strconv.Itoa(wantStatus),
							DurationMS:  time.Since(started).Milliseconds(),
						}, nil
					}
				}
			}
			// If completed requests were already observed with non-matching statuses, keep polling briefly in case a retry/second request arrives.
		} else {
			lastErr = err
		}

		if time.Now().After(deadline) {
			break
		}
		if err := sleepWithContext(ctx, v.opts.PollInterval); err != nil {
			lastErr = err
			break
		}
	}

	res := AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     VerdictFail,
		Actual:      formatIntSlice(observedStatuses),
		Expected:    strconv.Itoa(wantStatus),
		DurationMS:  time.Since(started).Milliseconds(),
	}
	if lastErr != nil {
		res.Error = lastErr.Error()
	}
	return res, nil
}

func (v *HardVerifier) evalConsoleZeroErrors(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	msgs, err := v.probe.ConsoleMessages(ctx)
	if err != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    "0",
			Error:       err.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	aborted := v.probe.AbortedMockPatterns()
	var realErrors []string
	for _, m := range msgs {
		lvl := strings.ToLower(strings.TrimSpace(m.Level))
		typ := strings.ToLower(strings.TrimSpace(m.Type))
		if lvl != "error" && typ != "error" {
			continue
		}
		if isAbortedMockConsoleMsg(m.Text, aborted) {
			continue
		}
		realErrors = append(realErrors, m.Text)
	}

	verdict := VerdictPass
	var errMsg string
	if len(realErrors) > 0 {
		verdict = VerdictFail
		errMsg = strings.Join(realErrors, "; ")
	}
	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     verdict,
		Actual:      strconv.Itoa(len(realErrors)),
		Expected:    "0",
		Error:       errMsg,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func (v *HardVerifier) evalPageZeroErrors(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	errs, err := v.probe.PageErrors(ctx)
	if err != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    "0",
			Error:       err.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	verdict := VerdictPass
	var errMsg string
	if len(errs) > 0 {
		verdict = VerdictFail
		parts := make([]string, 0, len(errs))
		for _, e := range errs {
			if e.Message != "" {
				parts = append(parts, e.Message)
			}
		}
		errMsg = strings.Join(parts, "; ")
	}
	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     verdict,
		Actual:      strconv.Itoa(len(errs)),
		Expected:    "0",
		Error:       errMsg,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

// MatchGlob matches URL or string patterns supporting **, *, and ? wildcards.
func MatchGlob(pattern, value string) bool {
	if pattern == "" {
		return value == ""
	}
	var b strings.Builder
	b.WriteByte('^')
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString(`[^/]*`)
			}
		case '?':
			b.WriteString(`[^/]`)
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	b.WriteByte('$')
	re, err := regexp.Compile(b.String())
	if err != nil {
		return pattern == value
	}
	return re.MatchString(value)
}

func isAbortedMockConsoleMsg(text string, abortedPatterns []string) bool {
	if !strings.Contains(text, "ERR_FAILED") && !strings.Contains(text, "Failed to load resource") {
		return false
	}
	for _, pat := range abortedPatterns {
		clean := strings.Trim(pat, "*")
		if clean != "" && strings.Contains(text, clean) {
			return true
		}
	}
	return false
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func formatExpected(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	default:
		return fmt.Sprintf("%v", val)
	}
}

func parseBool(v any) (bool, bool) {
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(b))
		return parsed, err == nil
	default:
		return false, false
	}
}

func parseInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		return parsed, err == nil
	default:
		return 0, false
	}
}

func formatIntSlice(vals []int) string {
	if len(vals) == 0 {
		return "[]"
	}
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = strconv.Itoa(v)
	}
	return "[" + strings.Join(parts, ",") + "]"
}
