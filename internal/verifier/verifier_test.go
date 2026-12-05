package verifier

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
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
)

type stubProbe struct {
	url          string
	waitMatched  bool
	texts        []string
	textIdx      atomic.Int32
	visStates    []bool
	visIdx       atomic.Int32
	requests     []driver.NetworkRequest
	consoleMsgs  []driver.ConsoleMessage
	pageErrors   []driver.PageError
	abortedMocks []string
}

func (s *stubProbe) CurrentURL(context.Context) (string, error) { return s.url, nil }
func (s *stubProbe) WaitForURL(context.Context, string, time.Duration) (string, bool, error) {
	return s.url, s.waitMatched, nil
}
func (s *stubProbe) ElementText(context.Context, spec.Target) (string, error) {
	if len(s.texts) == 0 {
		return "", nil
	}
	idx := int(s.textIdx.Add(1)) - 1
	if idx >= len(s.texts) {
		idx = len(s.texts) - 1
	}
	return s.texts[idx], nil
}
func (s *stubProbe) ElementVisible(context.Context, spec.Target) (bool, error) {
	if len(s.visStates) == 0 {
		return false, nil
	}
	idx := int(s.visIdx.Add(1)) - 1
	if idx >= len(s.visStates) {
		idx = len(s.visStates) - 1
	}
	return s.visStates[idx], nil
}
func (s *stubProbe) NetworkRequests(context.Context, string, string) ([]driver.NetworkRequest, error) {
	return s.requests, nil
}
func (s *stubProbe) ConsoleMessages(context.Context) ([]driver.ConsoleMessage, error) {
	return s.consoleMsgs, nil
}
func (s *stubProbe) PageErrors(context.Context) ([]driver.PageError, error) {
	return s.pageErrors, nil
}
func (s *stubProbe) AbortedMockPatterns() []string { return s.abortedMocks }

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern string
		value   string
		want    bool
	}{
		{"**/cart*", "http://127.0.0.1:4123/cart?seed=mug-24", true},
		{"**/cart*", "http://127.0.0.1:4123/checkout", false},
		{"**/order/confirmed*", "http://127.0.0.1:4123/order/confirmed?id=ORD-1001", true},
		{"http://127.0.0.1:*/cart", "http://127.0.0.1:4123/cart", true},
		{"http://127.0.0.1:*/cart", "http://127.0.0.1:4123/cart/extra", false},
	}
	for _, tc := range cases {
		if got := MatchGlob(tc.pattern, tc.value); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.value, got, tc.want)
		}
	}
}

func TestHardAssertionsAllKinds(t *testing.T) {
	status200 := 200
	status500 := 500
	probe := &stubProbe{
		url:          "http://127.0.0.1:4123/cart?seed=mug-24",
		texts:        []string{"$24.00", "$19.20"},
		visStates:    []bool{false, true},
		abortedMocks: []string{"**/analytics/**"},
		requests: []driver.NetworkRequest{
			{Method: "POST", URL: "http://127.0.0.1:4123/api/v2/promo/preview", Status: &status200},
		},
		consoleMsgs: []driver.ConsoleMessage{
			{Type: "log", Text: "cart mounted"},
			{Type: "error", Text: "Failed to load resource: net::ERR_FAILED http://127.0.0.1:4123/analytics/track"},
		},
	}
	v := NewHardVerifier(probe, HardOptions{PollTimeout: 200 * time.Millisecond, PollInterval: 10 * time.Millisecond})
	ctx := context.Background()

	// 1. url_matches
	res, err := v.EvaluateHard(ctx, spec.Assertion{ID: "a_url", Mode: "hard", Kind: "url_matches", Expected: "**/cart*"})
	if err != nil || res.Verdict != VerdictPass || res.CostUSD != 0 {
		t.Fatalf("url_matches failed: %+v err=%v", res, err)
	}

	// 2. text_equals (polls from $24.00 -> $19.20)
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:       "a_txt",
		Mode:     "hard",
		Kind:     "text_equals",
		Target:   &spec.Target{Primary: spec.Locator{By: "testid", Value: "cart-total"}},
		Expected: "$19.20",
	})
	if err != nil || res.Verdict != VerdictPass || res.Actual != "$19.20" {
		t.Fatalf("text_equals polling failed: %+v err=%v", res, err)
	}

	// 3. text_contains
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:       "a_txt_contains",
		Mode:     "hard",
		Kind:     "text_contains",
		Target:   &spec.Target{Primary: spec.Locator{By: "testid", Value: "cart-total"}},
		Expected: "19.20",
	})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("text_contains failed: %+v err=%v", res, err)
	}

	// 4. visible (polls false -> true)
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:       "a_vis",
		Mode:     "hard",
		Kind:     "visible",
		Target:   &spec.Target{Primary: spec.Locator{By: "testid", Value: "discount-badge"}},
		Expected: true,
	})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("visible polling failed: %+v err=%v", res, err)
	}

	// 5. network_status pass & fail
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:        "a_net",
		Mode:      "hard",
		Kind:      "network_status",
		URLFilter: "/api/v2/promo/preview",
		Method:    "POST",
		Expected:  float64(200),
	})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("network_status pass failed: %+v err=%v", res, err)
	}

	probe.requests = []driver.NetworkRequest{{Method: "POST", URL: "/api/v2/promo/preview", Status: &status500}}
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:        "a_net_fail",
		Mode:      "hard",
		Kind:      "network_status",
		URLFilter: "/api/v2/promo/preview",
		Method:    "POST",
		Expected:  200,
	})
	if err != nil || res.Verdict != VerdictFail {
		t.Fatalf("network_status expected FAIL on 500, got %+v err=%v", res, err)
	}

	// 6. console_zero_errors ignores aborted mock noise, fails on real console error
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "a_con", Mode: "hard", Kind: "console_zero_errors", Expected: true})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("console_zero_errors should ignore aborted mock, got %+v err=%v", res, err)
	}
	probe.consoleMsgs = append(probe.consoleMsgs, driver.ConsoleMessage{Level: "error", Text: "TypeError: boom"})
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "a_con_fail", Mode: "hard", Kind: "console_zero_errors", Expected: true})
	if err != nil || res.Verdict != VerdictFail || res.Actual != "1" {
		t.Fatalf("console_zero_errors should fail on real error, got %+v err=%v", res, err)
	}

	// 7. page_zero_errors
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "a_page_ok", Mode: "hard", Kind: "page_zero_errors", Expected: true})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("page_zero_errors pass failed: %+v err=%v", res, err)
	}
	probe.pageErrors = []driver.PageError{{Message: "Uncaught ReferenceError"}}
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "a_page_fail", Mode: "hard", Kind: "page_zero_errors", Expected: true})
	if err != nil || res.Verdict != VerdictFail {
		t.Fatalf("page_zero_errors fail check failed: %+v err=%v", res, err)
	}
}

func TestSoftNeverSilentPass(t *testing.T) {
	v := NewHardVerifier(&stubProbe{}, HardOptions{})
	res, err := v.EvaluateSoft(context.Background(), spec.Assertion{
		ID:       "soft_1",
		Mode:     "soft",
		Kind:     "visual_judge",
		Expected: "No overlap",
	}, "")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.Verdict != VerdictNeedsReview || res.CostUSD != 0 {
		t.Fatalf("expected NEEDS_REVIEW with $0 cost, got %+v", res)
	}
}

type extendedStubProbe struct {
	stubProbe
	enabled    bool
	checked    bool
	violations []driver.A11yViolation
	pixelDiff  driver.PixelDiffResult
}

func (e *extendedStubProbe) ElementEnabled(context.Context, spec.Target) (bool, error) {
	return e.enabled, nil
}
func (e *extendedStubProbe) ElementChecked(context.Context, spec.Target) (bool, error) {
	return e.checked, nil
}
func (e *extendedStubProbe) A11yViolations(context.Context) ([]driver.A11yViolation, error) {
	return e.violations, nil
}
func (e *extendedStubProbe) DiffScreenshot(context.Context, string, float64) (driver.PixelDiffResult, error) {
	return e.pixelDiff, nil
}

type stubModelProvider struct {
	name     string
	requests []model.RoleRequest
	fn       func(req model.RoleRequest) (model.ProviderResponse, error)
}

func (p *stubModelProvider) Name() string { return p.name }

func (p *stubModelProvider) CompleteJSON(_ context.Context, req model.RoleRequest) (model.ProviderResponse, error) {
	p.requests = append(p.requests, req)
	return p.fn(req)
}

func TestExtendedHardAssertions(t *testing.T) {
	probe := &extendedStubProbe{
		stubProbe: stubProbe{url: "http://127.0.0.1:4123/checkout"},
		enabled:   false,
		checked:   true,
		violations: []driver.A11yViolation{
			{ID: "label", Impact: "critical"},
			{ID: "color-contrast", Impact: "serious"},
		},
		pixelDiff: driver.PixelDiffResult{
			MismatchRatio:    0.042,
			MismatchedPixels: 310,
			DiffPath:         "diff.png",
		},
	}
	v := NewHardVerifier(probe, HardOptions{
		PollTimeout:  30 * time.Millisecond,
		PollInterval: 5 * time.Millisecond,
	})
	ctx := context.Background()
	tgt := &spec.Target{Primary: spec.Locator{By: "testid", Value: "submit-btn"}}

	// 1. disabled passes when enabled=false; enabled fails.
	res, err := v.EvaluateHard(ctx, spec.Assertion{ID: "h_dis", Mode: "hard", Kind: "disabled", Target: tgt})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("disabled pass failed: %+v err=%v", res, err)
	}
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "h_en_fail", Mode: "hard", Kind: "enabled", Target: tgt})
	if err != nil || res.Verdict != VerdictFail {
		t.Fatalf("enabled fail expected: %+v err=%v", res, err)
	}

	probe.enabled = true
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "h_en_ok", Mode: "hard", Kind: "enabled", Target: tgt})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("enabled pass failed: %+v err=%v", res, err)
	}

	// 2. checked passes when checked=true, fails when expected=false.
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "h_chk_ok", Mode: "hard", Kind: "checked", Target: tgt, Expected: true})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("checked pass failed: %+v err=%v", res, err)
	}
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "h_chk_fail", Mode: "hard", Kind: "checked", Target: tgt, Expected: false})
	if err != nil || res.Verdict != VerdictFail {
		t.Fatalf("checked fail expected: %+v err=%v", res, err)
	}

	// 3. a11y_max_violations pass & structured fail.
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "h_a11y_ok", Mode: "hard", Kind: "a11y_max_violations", Expected: 2})
	if err != nil || res.Verdict != VerdictPass || res.Actual != "2" {
		t.Fatalf("a11y pass failed: %+v err=%v", res, err)
	}
	res, err = v.EvaluateHard(ctx, spec.Assertion{ID: "h_a11y_fail", Mode: "hard", Kind: "a11y_max_violations", Expected: 0})
	if err != nil || res.Verdict != VerdictFail || !strings.Contains(res.Error, "label(critical)") {
		t.Fatalf("a11y fail should include structured violation summary: %+v err=%v", res, err)
	}

	// 4. pixel_diff_max fail & pass.
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:        "h_pix_fail",
		Mode:      "hard",
		Kind:      "pixel_diff_max",
		URLFilter: "/tmp/base.png",
		Expected:  0.02,
	})
	if err != nil || res.Verdict != VerdictFail || !strings.Contains(res.Error, "diff=diff.png") {
		t.Fatalf("pixel_diff_max fail expected diff details: %+v err=%v", res, err)
	}
	res, err = v.EvaluateHard(ctx, spec.Assertion{
		ID:   "h_pix_ok",
		Mode: "hard",
		Kind: "pixel_diff_max",
		Expected: map[string]any{
			"maxRatio":     0.05,
			"baselinePath": "/tmp/base.png",
		},
	})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("pixel_diff_max pass failed: %+v err=%v", res, err)
	}
}

func TestSoftJudgesRole03Role04GatingAndDisagreement(t *testing.T) {
	ctx := context.Background()
	probe := &extendedStubProbe{
		stubProbe: stubProbe{
			url:   "http://127.0.0.1:4123/checkout",
			texts: []string{"Order Confirmed #ORD-42"},
			requests: []driver.NetworkRequest{
				{RequestID: "r1", Method: "POST", URL: "/api/orders"},
			},
		},
	}

	t.Run("role04_ai_judged_and_grounded_with_nonce", func(t *testing.T) {
		p4 := &stubModelProvider{
			name: "p4",
			fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
				if !strings.Contains(req.UserPrompt, "AGENT_BROWSER_PAGE_CONTENT") {
					t.Fatalf("expected ADR-009 nonce boundaries on ROLE-04 prompt")
				}
				return model.ProviderResponse{
					Provider:  "p4",
					Model:     "judge-fast",
					TokensIn:  100,
					TokensOut: 50,
					Content:   `{"verdict":"PASS","confidence":0.94,"citedEvidenceIds":["snapshot_current","net_req#0"],"reasoning":"Confirmation text and order POST match expectation."}`,
				}, nil
			},
		}
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{model.RoleAssertionJudge: {p4}},
			PricingByProvider: map[string]model.Pricing{
				"p4": {InputPer1M: 1.0, OutputPer1M: 2.0},
			},
		})
		v := NewHardVerifier(probe, HardOptions{Router: router, Origin: "http://127.0.0.1:4123"})
		res, err := v.EvaluateSoft(ctx, spec.Assertion{
			ID:       "s_judge",
			Mode:     "soft",
			Kind:     "semantic_match",
			Expected: "Confirmation banner matches submitted order",
		}, "- heading \"Order Confirmed\"")
		if err != nil {
			t.Fatalf("EvaluateSoft err: %v", err)
		}
		if res.Verdict != VerdictAIJudged || res.Confidence == nil || *res.Confidence < 0.90 || res.CostUSD <= 0 {
			t.Fatalf("expected AI_JUDGED with cost > 0, got %+v", res)
		}
	})

	t.Run("low_confidence_or_inconclusive_or_hallucinated_citation_yields_needs_review", func(t *testing.T) {
		// 1. Confidence < 0.80 -> NEEDS_REVIEW
		routerLow := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleAssertionJudge: {&stubModelProvider{
					name: "p4-low",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "p4-low",
							Content:  `{"verdict":"PASS","confidence":0.74,"citedEvidenceIds":["snapshot_current"],"reasoning":"Looks mostly right"}`,
						}, nil
					},
				}},
			},
		})
		vLow := NewHardVerifier(probe, HardOptions{Router: routerLow})
		resLow, _ := vLow.EvaluateSoft(ctx, spec.Assertion{ID: "s_low", Mode: "soft", Kind: "semantic_match", Expected: "ok"}, "snap")
		if resLow.Verdict != VerdictNeedsReview {
			t.Fatalf("expected NEEDS_REVIEW when confidence 0.74 < 0.80, got %+v", resLow)
		}

		// 2. INCONCLUSIVE -> NEEDS_REVIEW
		routerInc := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleVisualVerifier: {&stubModelProvider{
					name: "p3-inc",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "p3-inc",
							Content:  `{"verdict":"INCONCLUSIVE","confidence":0.95,"regionBoxes":[],"citedDiffMetrics":["mismatchRatio=0.01"],"reasoning":"Overlay obscures card"}`,
						}, nil
					},
				}},
			},
		})
		vInc := NewHardVerifier(probe, HardOptions{Router: routerInc})
		resInc, _ := vInc.EvaluateSoft(ctx, spec.Assertion{ID: "s_inc", Mode: "soft", Kind: "visual_judge", Expected: "no overlap"}, "visual")
		if resInc.Verdict != VerdictNeedsReview {
			t.Fatalf("expected NEEDS_REVIEW on INCONCLUSIVE, got %+v", resInc)
		}

		// 3. Hallucinated citedEvidenceIds rejected by ASY-MOD-SCHEMA -> fail-safe NEEDS_REVIEW
		routerHall := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleAssertionJudge: {&stubModelProvider{
					name: "p4-hall",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "p4-hall",
							Content:  `{"verdict":"PASS","confidence":0.99,"citedEvidenceIds":["invented_fake_id"],"reasoning":"Trust me"}`,
						}, nil
					},
				}},
			},
		})
		vHall := NewHardVerifier(probe, HardOptions{Router: routerHall})
		resHall, _ := vHall.EvaluateSoft(ctx, spec.Assertion{ID: "s_hall", Mode: "soft", Kind: "semantic_match", Expected: "ok"}, "snap")
		if resHall.Verdict != VerdictNeedsReview || !strings.Contains(resHall.Error, model.ErrCodeSchema) {
			t.Fatalf("expected NEEDS_REVIEW with ASY-MOD-SCHEMA on hallucinated citation, got %+v", resHall)
		}
	})

	t.Run("role03_visual_pass_and_composite_disagreement_needs_review", func(t *testing.T) {
		routerAgree := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleVisualVerifier: {&stubModelProvider{
					name: "p3-ok",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "p3-ok",
							Content:  `{"verdict":"PASS","confidence":0.91,"regionBoxes":[{"x":10,"y":20,"w":120,"h":40}],"citedDiffMetrics":["mismatchRatio=0.002"],"reasoning":"No layout regression"}`,
						}, nil
					},
				}},
			},
		})
		vVis := NewHardVerifier(probe, HardOptions{Router: routerAgree})
		resVis, _ := vVis.EvaluateSoft(ctx, spec.Assertion{ID: "s_vis", Mode: "soft", Kind: "visual_judge", Expected: "clean layout"}, "diff")
		if resVis.Verdict != VerdictAIJudged || len(resVis.RegionBoxes) != 1 || resVis.JudgeRole != "ROLE-03" {
			t.Fatalf("expected ROLE-03 AI_JUDGED with regionBoxes, got %+v", resVis)
		}

		routerDisagree := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleVisualVerifier: {&stubModelProvider{
					name: "p3-fail",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "p3-fail",
							Content:  `{"verdict":"FAIL","confidence":0.90,"regionBoxes":[{"x":0,"y":0,"w":80,"h":20}],"citedDiffMetrics":["overlap=true"],"reasoning":"Badge overlaps total"}`,
						}, nil
					},
				}},
				model.RoleAssertionJudge: {&stubModelProvider{
					name: "p4-pass",
					fn: func(model.RoleRequest) (model.ProviderResponse, error) {
						return model.ProviderResponse{
							Provider: "p4-pass",
							Content:  `{"verdict":"PASS","confidence":0.95,"citedEvidenceIds":["snapshot_current"],"reasoning":"Text nodes exist"}`,
						}, nil
					},
				}},
			},
		})
		vComp := NewHardVerifier(probe, HardOptions{Router: routerDisagree})
		resComp, _ := vComp.EvaluateSoft(ctx, spec.Assertion{ID: "s_comp", Mode: "soft", Kind: "composite_soft", Expected: "Badge readable without overlap"}, "snap")
		if resComp.Verdict != VerdictNeedsReview || !strings.Contains(resComp.Error, "disagreement") || resComp.JudgeRole != "ROLE-03+ROLE-04" {
			t.Fatalf("expected NEEDS_REVIEW on ROLE-03 vs ROLE-04 disagreement, got %+v", resComp)
		}
	})
}

type stubDesktopProbe struct {
	windowFound  bool
	surfaceFound bool
	notifText    string
	props        map[string]string
}

func (s *stubDesktopProbe) WindowExists(context.Context, string) (bool, error) {
	return s.windowFound, nil
}
func (s *stubDesktopProbe) SurfacePresent(context.Context, string) (bool, error) {
	return s.surfaceFound, nil
}
func (s *stubDesktopProbe) NotificationText(context.Context) (string, error) {
	return s.notifText, nil
}
func (s *stubDesktopProbe) DesktopProperty(_ context.Context, _ spec.Target, property string) (string, error) {
	return s.props[property], nil
}

func TestDesktopHardAssertionsAndDesktopProp(t *testing.T) {
	dp := &stubDesktopProbe{
		windowFound:  true,
		surfaceFound: true,
		notifText:    "Exported invoice-test.pdf",
		props: map[string]string{
			"checked": "true",
			"enabled": "true",
			"value":   "invoice-test.pdf",
		},
	}
	v := NewHardVerifier(nil, HardOptions{
		PollTimeout:  80 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
		DesktopProbe: dp,
	})
	ctx := context.Background()
	target := &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "textfield", Name: "Save As:"}}

	cases := []struct {
		name      string
		assertion spec.Assertion
		want      Verdict
	}{
		{
			name:      "desktop_window_exists_pass",
			assertion: spec.Assertion{ID: "a1", Mode: "hard", Kind: "desktop_window_exists", Expected: "AcmeNotes"},
			want:      VerdictPass,
		},
		{
			name:      "desktop_surface_present_pass",
			assertion: spec.Assertion{ID: "a2", Mode: "hard", Kind: "desktop_surface_present", Expected: "sheet"},
			want:      VerdictPass,
		},
		{
			name:      "desktop_notification_text_pass",
			assertion: spec.Assertion{ID: "a3", Mode: "hard", Kind: "desktop_notification_text", Expected: "invoice-test.pdf"},
			want:      VerdictPass,
		},
		{
			name: "desktop_prop_map_bool_pass",
			assertion: spec.Assertion{
				ID:       "a4",
				Mode:     "hard",
				Kind:     "desktop_prop",
				Target:   target,
				Expected: map[string]any{"property": "checked", "value": true},
			},
			want: VerdictPass,
		},
		{
			name: "desktop_prop_shorthand_pass",
			assertion: spec.Assertion{
				ID:       "a5",
				Mode:     "hard",
				Kind:     "desktop_prop",
				Target:   target,
				Expected: "enabled=true",
			},
			want: VerdictPass,
		},
		{
			name: "desktop_prop_contains_pass",
			assertion: spec.Assertion{
				ID:       "a6",
				Mode:     "hard",
				Kind:     "desktop_prop",
				Target:   target,
				Expected: map[string]any{"property": "value", "contains": "invoice-test"},
			},
			want: VerdictPass,
		},
		{
			name: "desktop_prop_mismatch_fails",
			assertion: spec.Assertion{
				ID:       "a7",
				Mode:     "hard",
				Kind:     "desktop_prop",
				Target:   target,
				Expected: map[string]any{"property": "value", "value": "other.pdf"},
			},
			want: VerdictFail,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := v.EvaluateHard(ctx, tc.assertion)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Verdict != tc.want || res.CostUSD != 0 {
				t.Fatalf("expected verdict=%s cost=0, got %+v", tc.want, res)
			}
		})
	}
}

type vitalsStubProbe struct {
	*stubProbe
	vitals    driver.WebVitals
	vitalsErr error
}

func (s *vitalsStubProbe) WebVitals(context.Context) (driver.WebVitals, error) {
	return s.vitals, s.vitalsErr
}

func ptrFloat64(v float64) *float64 { return &v }

func TestVitalsThresholdHardAssertion(t *testing.T) {
	ctx := context.Background()
	probe := &vitalsStubProbe{
		stubProbe: &stubProbe{url: "http://127.0.0.1:3000"},
		vitals: driver.WebVitals{
			LCP:  ptrFloat64(1850),
			CLS:  ptrFloat64(0.05),
			TTFB: ptrFloat64(120),
		},
	}
	v := NewHardVerifier(probe, HardOptions{PollTimeout: 20 * time.Millisecond, PollInterval: 5 * time.Millisecond})

	cases := []struct {
		name         string
		assertion    spec.Assertion
		wantVerdict  Verdict
		wantContains string
	}{
		{
			name: "map_thresholds_pass",
			assertion: spec.Assertion{
				ID:       "vt1",
				Mode:     "hard",
				Kind:     "vitals_threshold",
				Expected: map[string]any{"lcp": 2500.0, "cls": 0.1},
			},
			wantVerdict:  VerdictPass,
			wantContains: "lcp=1850",
		},
		{
			name: "shorthand_thresholds_pass",
			assertion: spec.Assertion{
				ID:       "vt2",
				Mode:     "hard",
				Kind:     "vitals_threshold",
				Expected: "lcp<=2500, cls<=0.1, ttfb<=200",
			},
			wantVerdict:  VerdictPass,
			wantContains: "ttfb=120",
		},
		{
			name: "exceeds_threshold_fails",
			assertion: spec.Assertion{
				ID:       "vt3",
				Mode:     "hard",
				Kind:     "vitals_threshold",
				Expected: "lcp<=1500,cls<=0.1",
			},
			wantVerdict:  VerdictFail,
			wantContains: "lcp=1850 exceeds max 1500",
		},
		{
			name: "missing_metric_fails",
			assertion: spec.Assertion{
				ID:       "vt4",
				Mode:     "hard",
				Kind:     "vitals_threshold",
				Expected: map[string]any{"inp": 200.0},
			},
			wantVerdict:  VerdictFail,
			wantContains: "inp=missing",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := v.EvaluateHard(ctx, tc.assertion)
			if err != nil {
				t.Fatalf("EvaluateHard error: %v", err)
			}
			if res.Verdict != tc.wantVerdict || res.CostUSD != 0 {
				t.Fatalf("expected verdict=%s cost=0, got %+v", tc.wantVerdict, res)
			}
			if tc.wantContains != "" && !strings.Contains(res.Actual, tc.wantContains) && !strings.Contains(res.Error, tc.wantContains) && !strings.Contains(res.Reasoning, tc.wantContains) {
				t.Fatalf("expected diagnostic %q in %+v", tc.wantContains, res)
			}
		})
	}
}

func writeTestPNGFile(t *testing.T, dir, name string) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 20, G: 120, B: 220, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}
	return p
}

func TestVisualSoftRole03AttachesVerifiedScreenshotsAndFallbacks(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	beforeFile := writeTestPNGFile(t, tmpDir, "before.png")
	afterFile := writeTestPNGFile(t, tmpDir, "after.png")
	diffFile := writeTestPNGFile(t, tmpDir, "diff.png")

	t.Run("attaches_before_after_diff_when_redaction_verified", func(t *testing.T) {
		var capturedReq model.RoleRequest
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleVisualVerifier: {&stubModelProvider{
					name: "v3",
					fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
						capturedReq = req
						return model.ProviderResponse{
							Provider:  "v3",
							Model:     "vision-1",
							TokensIn:  200,
							TokensOut: 50,
							Content:   `{"verdict":"PASS","confidence":0.91,"regionBoxes":[{"x":10,"y":20,"w":100,"h":40}],"citedDiffMetrics":["mismatchRatio=0.01"],"reasoning":"Layout matches promo state."}`,
						}, nil
					},
				}},
			},
			PricingByProvider: map[string]model.Pricing{"v3": {InputPer1M: 1.0, OutputPer1M: 2.0}},
		})

		probe := &extendedStubProbe{
			stubProbe: stubProbe{url: "http://127.0.0.1:4123/cart"},
			pixelDiff: driver.PixelDiffResult{MismatchRatio: 0.01, DiffPath: diffFile},
		}
		v := NewHardVerifier(probe, HardOptions{Router: router, Origin: "http://127.0.0.1:4123"})

		evJSON, _ := json.Marshal(map[string]any{
			"snapshot_current":  `- button "Apply"`,
			"beforePath":        beforeFile,
			"afterPath":         afterFile,
			"redactionVerified": true,
		})
		res, err := v.EvaluateSoft(ctx, spec.Assertion{
			ID:        "s_vis_ok",
			Mode:      "soft",
			Kind:      "visual_judge",
			URLFilter: "/tmp/base.png",
			Expected:  "Discount badge appears cleanly",
		}, string(evJSON))
		if err != nil {
			t.Fatalf("EvaluateSoft err: %v", err)
		}
		if res.Verdict != VerdictAIJudged || len(res.RegionBoxes) != 1 || res.CostUSD <= 0 {
			t.Fatalf("expected AI_JUDGED with regionBoxes and cost>0, got %+v", res)
		}
		if len(capturedReq.Images) != 3 {
			t.Fatalf("expected 3 attached images (before, after, diff), got %d", len(capturedReq.Images))
		}
		if capturedReq.Images[0].Label != "before.png" || capturedReq.Images[1].Label != "after.png" || capturedReq.Images[2].Label != "diff.png" {
			t.Fatalf("unexpected image labels: %+v", capturedReq.Images)
		}
		if !capturedReq.Images[0].RedactionVerified {
			t.Fatalf("expected RedactionVerified=true on attached ROLE-03 images")
		}
	})

	t.Run("omits_unredacted_or_missing_images_and_keeps_metadata_fallback", func(t *testing.T) {
		var capturedReq model.RoleRequest
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleVisualVerifier: {&stubModelProvider{
					name: "v3",
					fn: func(req model.RoleRequest) (model.ProviderResponse, error) {
						capturedReq = req
						return model.ProviderResponse{
							Provider: "v3",
							Content:  `{"verdict":"PASS","confidence":0.65,"regionBoxes":[],"citedDiffMetrics":[],"reasoning":"No screenshots attached; low confidence."}`,
						}, nil
					},
				}},
			},
		})
		v := NewHardVerifier(&stubProbe{url: "http://127.0.0.1:4123"}, HardOptions{Router: router})

		// redactionVerified=false must drop images and fall back gracefully.
		unverifiedJSON, _ := json.Marshal(map[string]any{
			"snapshot_current":  `- text "Cart"`,
			"afterPath":         afterFile,
			"redactionVerified": false,
		})
		res, err := v.EvaluateSoft(ctx, spec.Assertion{
			ID:       "s_vis_unredacted",
			Mode:     "soft",
			Kind:     "visual_judge",
			Expected: "Cart header aligned",
		}, string(unverifiedJSON))
		if err != nil {
			t.Fatalf("EvaluateSoft err: %v", err)
		}
		if len(capturedReq.Images) != 0 {
			t.Fatalf("expected 0 images when redactionVerified=false, got %d", len(capturedReq.Images))
		}
		if !strings.Contains(capturedReq.UserPrompt, "unverified_screenshots_omitted") {
			t.Fatalf("expected metadata note about omitted unverified screenshots")
		}
		if res.Verdict != VerdictNeedsReview {
			t.Fatalf("expected NEEDS_REVIEW for low confidence 0.65, got %+v", res)
		}
	})
}
