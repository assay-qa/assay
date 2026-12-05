package verifier

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
)

const (
	defaultPollTimeout  = 4 * time.Second
	defaultPollInterval = 100 * time.Millisecond
	defaultURLWait      = 6 * time.Second
)

// HardOptions configures polling behavior and optional Model SPI routing for Hard and Soft assertions.
type HardOptions struct {
	PollTimeout  time.Duration
	PollInterval time.Duration
	URLWait      time.Duration
	Router       *model.RoleRouter
	Origin       string
	DesktopProbe driver.DesktopProbe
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
	switch a.Kind {
	case "desktop_window_exists", "desktop_surface_present", "desktop_notification_text", "desktop_prop":
		return v.evalDesktopAssertion(ctx, a, t0)
	}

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
	case "enabled", "disabled":
		return v.evalEnabled(ctx, a, t0)
	case "checked":
		return v.evalChecked(ctx, a, t0)
	case "a11y_max_violations":
		return v.evalA11yMaxViolations(ctx, a, t0)
	case "pixel_diff_max":
		return v.evalPixelDiffMax(ctx, a, t0)
	case "vitals_threshold":
		return v.evalVitalsThreshold(ctx, a, t0)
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

// EvaluateSoft evaluates explicitly flagged soft assertions via ROLE-03/ROLE-04 with fail-safe NEEDS_REVIEW gating.
func (v *HardVerifier) EvaluateSoft(ctx context.Context, a spec.Assertion, boundedEvidence string) (AssertionResult, error) {
	return v.evaluateSoftWithJudges(ctx, a, boundedEvidence)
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

func (v *HardVerifier) evalEnabled(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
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
	ext, ok := v.probe.(driver.ExtendedWebProbe)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (%s) requires driver.ExtendedWebProbe", a.ID, a.Kind),
			DurationMS:  time.Since(started).Milliseconds(),
		}, fmt.Errorf("probe does not implement ExtendedWebProbe")
	}

	wantEnabled := a.Kind == "enabled"
	if b, ok := parseBool(a.Expected); ok {
		if a.Kind == "enabled" {
			wantEnabled = b
		} else {
			wantEnabled = !b
		}
	}

	deadline := time.Now().Add(v.opts.PollTimeout)
	actual := false
	var lastErr error
	for {
		enabled, err := ext.ElementEnabled(ctx, *a.Target)
		if err == nil {
			actual = enabled
			lastErr = nil
			if actual == wantEnabled {
				return AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "hard",
					Verdict:     VerdictPass,
					Actual:      strconv.FormatBool(actual),
					Expected:    strconv.FormatBool(wantEnabled),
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
		Actual:      strconv.FormatBool(actual),
		Expected:    strconv.FormatBool(wantEnabled),
		DurationMS:  time.Since(started).Milliseconds(),
	}
	if lastErr != nil {
		res.Error = lastErr.Error()
	}
	return res, nil
}

func (v *HardVerifier) evalChecked(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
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
	ext, ok := v.probe.(driver.ExtendedWebProbe)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (%s) requires driver.ExtendedWebProbe", a.ID, a.Kind),
			DurationMS:  time.Since(started).Milliseconds(),
		}, fmt.Errorf("probe does not implement ExtendedWebProbe")
	}

	wantChecked := true
	if b, ok := parseBool(a.Expected); ok {
		wantChecked = b
	}

	deadline := time.Now().Add(v.opts.PollTimeout)
	actual := false
	var lastErr error
	for {
		checked, err := ext.ElementChecked(ctx, *a.Target)
		if err == nil {
			actual = checked
			lastErr = nil
			if actual == wantChecked {
				return AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "hard",
					Verdict:     VerdictPass,
					Actual:      strconv.FormatBool(actual),
					Expected:    strconv.FormatBool(wantChecked),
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
		Actual:      strconv.FormatBool(actual),
		Expected:    strconv.FormatBool(wantChecked),
		DurationMS:  time.Since(started).Milliseconds(),
	}
	if lastErr != nil {
		res.Error = lastErr.Error()
	}
	return res, nil
}

func (v *HardVerifier) evalA11yMaxViolations(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	ext, ok := v.probe.(driver.ExtendedWebProbe)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       "a11y_max_violations requires driver.ExtendedWebProbe",
			DurationMS:  time.Since(started).Milliseconds(),
		}, fmt.Errorf("probe does not implement ExtendedWebProbe")
	}

	maxViolations := 0
	if a.Expected != nil {
		parsed, ok := parseInt(a.Expected)
		if !ok || parsed < 0 {
			return AssertionResult{
				AssertionID: a.ID,
				Kind:        a.Kind,
				Mode:        "hard",
				Verdict:     VerdictFail,
				Expected:    formatExpected(a.Expected),
				Error:       fmt.Sprintf("a11y_max_violations expected non-negative integer, got %v", a.Expected),
				DurationMS:  time.Since(started).Milliseconds(),
			}, nil
		}
		maxViolations = parsed
	}

	violations, err := ext.A11yViolations(ctx)
	if err != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    fmt.Sprintf("<= %d", maxViolations),
			Error:       err.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	if len(violations) <= maxViolations {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictPass,
			Actual:      strconv.Itoa(len(violations)),
			Expected:    fmt.Sprintf("<= %d", maxViolations),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	summaries := make([]string, 0, len(violations))
	for _, viol := range violations {
		part := viol.ID
		if part == "" {
			part = "a11y-violation"
		}
		if viol.Impact != "" {
			part += "(" + viol.Impact + ")"
		}
		summaries = append(summaries, part)
	}
	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     VerdictFail,
		Actual:      strconv.Itoa(len(violations)),
		Expected:    fmt.Sprintf("<= %d", maxViolations),
		Error:       fmt.Sprintf("%d a11y violations exceed max %d: %s", len(violations), maxViolations, strings.Join(summaries, ", ")),
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func (v *HardVerifier) evalPixelDiffMax(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	ext, ok := v.probe.(driver.ExtendedWebProbe)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       "pixel_diff_max requires driver.ExtendedWebProbe",
			DurationMS:  time.Since(started).Milliseconds(),
		}, fmt.Errorf("probe does not implement ExtendedWebProbe")
	}

	maxRatio, baselinePath, parseErr := parsePixelDiffParams(a)
	if parseErr != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    formatExpected(a.Expected),
			Error:       parseErr.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	diffRes, err := ext.DiffScreenshot(ctx, baselinePath, maxRatio)
	if err != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    fmt.Sprintf("<= %.4f", maxRatio),
			Error:       err.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	if diffRes.MismatchRatio <= maxRatio {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictPass,
			Actual:      fmt.Sprintf("%.4f", diffRes.MismatchRatio),
			Expected:    fmt.Sprintf("<= %.4f", maxRatio),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	errDetail := fmt.Sprintf("pixel mismatch ratio %.4f exceeds max %.4f (%d mismatched pixels)", diffRes.MismatchRatio, maxRatio, diffRes.MismatchedPixels)
	if diffRes.DiffPath != "" {
		errDetail += fmt.Sprintf(" [diff=%s]", diffRes.DiffPath)
	}
	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     VerdictFail,
		Actual:      fmt.Sprintf("%.4f", diffRes.MismatchRatio),
		Expected:    fmt.Sprintf("<= %.4f", maxRatio),
		Error:       errDetail,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func parsePixelDiffParams(a spec.Assertion) (float64, string, error) {
	baselinePath := strings.TrimSpace(a.URLFilter)
	var maxRatio float64
	gotRatio := false

	switch val := a.Expected.(type) {
	case map[string]any:
		for _, k := range []string{"max", "maxRatio", "threshold"} {
			if raw, exists := val[k]; exists {
				if parsed, ok := parseFloat(raw); ok {
					maxRatio = parsed
					gotRatio = true
					break
				}
			}
		}
		for _, k := range []string{"baseline", "baselinePath"} {
			if raw, exists := val[k]; exists {
				if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
					baselinePath = strings.TrimSpace(s)
					break
				}
			}
		}
	default:
		if parsed, ok := parseFloat(val); ok {
			maxRatio = parsed
			gotRatio = true
		}
	}

	if !gotRatio || maxRatio < 0 || maxRatio > 1 {
		return 0, "", fmt.Errorf("pixel_diff_max requires expected max ratio in [0, 1], got %v", a.Expected)
	}
	if baselinePath == "" {
		return 0, "", fmt.Errorf("pixel_diff_max requires baseline screenshot path (urlFilter or expected.baselinePath)")
	}
	return maxRatio, baselinePath, nil
}

func (v *HardVerifier) evalVitalsThreshold(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	vp, ok := v.probe.(driver.VitalsProbe)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       "vitals_threshold requires driver.VitalsProbe",
			DurationMS:  time.Since(started).Milliseconds(),
		}, fmt.Errorf("probe does not implement VitalsProbe")
	}

	thresholds, parseErr := parseVitalsThresholds(a.Expected)
	if parseErr != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    formatExpected(a.Expected),
			Error:       parseErr.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	vitals, err := vp.WebVitals(ctx)
	if err != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    formatVitalsThresholds(thresholds),
			Error:       err.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	actualByMetric := map[string]*float64{
		"lcp":  vitals.LCP,
		"cls":  vitals.CLS,
		"ttfb": vitals.TTFB,
		"fcp":  vitals.FCP,
		"inp":  vitals.INP,
	}

	var actualParts []string
	var failures []string
	for _, metric := range []string{"lcp", "cls", "ttfb", "fcp", "inp"} {
		maxVal, wantMetric := thresholds[metric]
		if !wantMetric {
			continue
		}
		gotPtr := actualByMetric[metric]
		if gotPtr == nil {
			actualParts = append(actualParts, fmt.Sprintf("%s=missing", metric))
			failures = append(failures, fmt.Sprintf("%s metric unavailable (expected <= %s)", metric, formatFloatCompact(maxVal)))
			continue
		}
		actualParts = append(actualParts, fmt.Sprintf("%s=%s", metric, formatFloatCompact(*gotPtr)))
		if *gotPtr > maxVal {
			failures = append(failures, fmt.Sprintf("%s=%s exceeds max %s", metric, formatFloatCompact(*gotPtr), formatFloatCompact(maxVal)))
		}
	}

	expectedStr := formatVitalsThresholds(thresholds)
	actualStr := strings.Join(actualParts, ", ")
	if len(failures) > 0 {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Actual:      actualStr,
			Expected:    expectedStr,
			Error:       strings.Join(failures, "; "),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	return AssertionResult{
		AssertionID: a.ID,
		Kind:        a.Kind,
		Mode:        "hard",
		Verdict:     VerdictPass,
		Actual:      actualStr,
		Expected:    expectedStr,
		DurationMS:  time.Since(started).Milliseconds(),
	}, nil
}

func parseVitalsThresholds(raw any) (map[string]float64, error) {
	thresholds := make(map[string]float64)
	addMetric := func(rawKey string, val any) error {
		canon := canonicalVitalMetric(rawKey)
		if canon == "" {
			return nil
		}
		parsed, ok := parseFloat(val)
		if !ok || parsed < 0 {
			return fmt.Errorf("vitals_threshold metric %q requires non-negative number, got %v", rawKey, val)
		}
		thresholds[canon] = parsed
		return nil
	}

	switch val := raw.(type) {
	case map[string]any:
		for k, v := range val {
			if err := addMetric(k, v); err != nil {
				return nil, err
			}
		}
	case string:
		for _, part := range strings.Split(val, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			var k, v string
			var found bool
			if left, right, ok := strings.Cut(p, "<="); ok {
				k, v, found = left, right, true
			} else if left, right, ok := strings.Cut(p, "="); ok {
				k, v, found = left, right, true
			}
			if !found {
				return nil, fmt.Errorf("vitals_threshold string %q must use metric<=value or metric=value", p)
			}
			if err := addMetric(k, v); err != nil {
				return nil, err
			}
		}
	default:
		return nil, fmt.Errorf("vitals_threshold requires expected metric map or string, got %T", raw)
	}

	if len(thresholds) == 0 {
		return nil, fmt.Errorf("vitals_threshold requires at least one metric threshold (lcp, cls, ttfb, fcp, inp)")
	}
	return thresholds, nil
}

func canonicalVitalMetric(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.TrimPrefix(norm, "max_")
	norm = strings.TrimPrefix(norm, "max")
	norm = strings.TrimSuffix(norm, "_ms")
	norm = strings.TrimSuffix(norm, "ms")
	norm = strings.Trim(norm, "_-")
	switch norm {
	case "lcp", "cls", "ttfb", "fcp", "inp":
		return norm
	default:
		return ""
	}
}

func formatVitalsThresholds(thresholds map[string]float64) string {
	var parts []string
	for _, metric := range []string{"lcp", "cls", "ttfb", "fcp", "inp"} {
		if v, ok := thresholds[metric]; ok {
			parts = append(parts, fmt.Sprintf("%s<=%s", metric, formatFloatCompact(v)))
		}
	}
	return strings.Join(parts, ", ")
}

func formatFloatCompact(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func parseFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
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

func (v *HardVerifier) resolveDesktopProbe() driver.DesktopProbe {
	if v.opts.DesktopProbe != nil {
		return v.opts.DesktopProbe
	}
	if dp, ok := v.probe.(driver.DesktopProbe); ok {
		return dp
	}
	return nil
}

func (v *HardVerifier) evalDesktopAssertion(ctx context.Context, a spec.Assertion, started time.Time) (AssertionResult, error) {
	dp := v.resolveDesktopProbe()
	if dp == nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (%s) requires a DesktopProbe driver", a.ID, a.Kind),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	if a.Kind == "desktop_prop" {
		return v.evalDesktopProp(ctx, dp, a, started)
	}

	want := formatExpected(a.Expected)
	deadline := time.Now().Add(v.opts.PollTimeout)
	actual := ""
	var lastErr error

	for {
		matched := false
		switch a.Kind {
		case "desktop_window_exists":
			ok, err := dp.WindowExists(ctx, want)
			if err != nil {
				lastErr = err
			} else {
				actual = strconv.FormatBool(ok)
				lastErr = nil
				matched = ok
			}
		case "desktop_surface_present":
			ok, err := dp.SurfacePresent(ctx, want)
			if err != nil {
				lastErr = err
			} else {
				actual = strconv.FormatBool(ok)
				lastErr = nil
				matched = ok
			}
		case "desktop_notification_text":
			txt, err := dp.NotificationText(ctx)
			if err != nil {
				lastErr = err
			} else {
				actual = txt
				lastErr = nil
				matched = want == "" || strings.Contains(txt, want)
			}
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

func (v *HardVerifier) evalDesktopProp(ctx context.Context, dp driver.DesktopProbe, a spec.Assertion, started time.Time) (AssertionResult, error) {
	if a.Target == nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (desktop_prop) requires target", a.ID),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}
	propProbe, ok := dp.(driver.DesktopPropertyProbe)
	if !ok {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Error:       fmt.Sprintf("assertion %s (desktop_prop) requires a driver implementing DesktopPropertyProbe", a.ID),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	propName, wantVal, containsMode, parseErr := parseDesktopPropParams(a)
	if parseErr != nil {
		return AssertionResult{
			AssertionID: a.ID,
			Kind:        a.Kind,
			Mode:        "hard",
			Verdict:     VerdictFail,
			Expected:    formatExpected(a.Expected),
			Error:       parseErr.Error(),
			DurationMS:  time.Since(started).Milliseconds(),
		}, nil
	}

	deadline := time.Now().Add(v.opts.PollTimeout)
	actual := ""
	var lastErr error

	for {
		val, err := propProbe.DesktopProperty(ctx, *a.Target, propName)
		if err == nil {
			actual = strings.TrimSpace(val)
			lastErr = nil
			if matchDesktopPropValue(actual, wantVal, containsMode) {
				return AssertionResult{
					AssertionID: a.ID,
					Kind:        a.Kind,
					Mode:        "hard",
					Verdict:     VerdictPass,
					Actual:      actual,
					Expected:    fmt.Sprintf("%s=%s", propName, wantVal),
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
		Expected:    fmt.Sprintf("%s=%s", propName, wantVal),
		DurationMS:  time.Since(started).Milliseconds(),
	}
	if lastErr != nil {
		res.Error = lastErr.Error()
	}
	return res, nil
}

func parseDesktopPropParams(a spec.Assertion) (propName, wantVal string, containsMode bool, err error) {
	propName = strings.TrimSpace(a.Method)
	if propName == "" {
		propName = strings.TrimSpace(a.URLFilter)
	}

	switch val := a.Expected.(type) {
	case map[string]any:
		for _, k := range []string{"property", "prop", "name"} {
			if raw, ok := val[k]; ok {
				if s := strings.TrimSpace(formatExpected(raw)); s != "" {
					propName = s
					break
				}
			}
		}
		if raw, ok := val["contains"]; ok {
			containsMode = true
			wantVal = formatExpected(raw)
		} else {
			for _, k := range []string{"value", "expected"} {
				if raw, ok := val[k]; ok {
					wantVal = formatExpected(raw)
					break
				}
			}
		}
	case string:
		if propName == "" {
			if k, v, hasEq := strings.Cut(val, "="); hasEq {
				propName = strings.TrimSpace(k)
				wantVal = strings.TrimSpace(v)
			}
		} else {
			wantVal = strings.TrimSpace(val)
		}
	default:
		wantVal = formatExpected(a.Expected)
	}

	if propName == "" {
		return "", "", false, fmt.Errorf("desktop_prop requires property name (expected.property, expected=\"prop=val\", or method)")
	}
	return propName, wantVal, containsMode, nil
}

func matchDesktopPropValue(actual, want string, containsMode bool) bool {
	if containsMode {
		return strings.Contains(actual, want)
	}
	if strings.EqualFold(want, "true") || strings.EqualFold(want, "false") {
		return strings.EqualFold(actual, want)
	}
	return actual == want
}
