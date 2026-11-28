package verifier

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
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
