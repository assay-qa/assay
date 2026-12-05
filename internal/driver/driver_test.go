package driver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/spec"
)

type recordedCall struct {
	args []string
	env  []string
}

func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func argValue(args []string, flag string) (string, bool) {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1], true
		}
	}
	return "", false
}

func TestOpenAndCloseSessionWithMocks(t *testing.T) {
	var calls []recordedCall
	drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
		calls = append(calls, recordedCall{args: args, env: env})
		return CommandOutput{Stdout: `{"success":true,"data":{}}`, ExitCode: 0}, nil
	}))
	drv.ConfigureSession(SessionConfig{
		BaseURL:        "http://127.0.0.1:4123",
		AllowedDomains: []string{"127.0.0.1"},
		NetworkMocks: []spec.NetworkMock{
			{URLPattern: "**/analytics/**", Mode: "abort", ResourceTypes: []string{"script", "fetch"}},
			{URLPattern: "**/api/v2/promo/preview", Mode: "fulfill", AllowOrigin: "http://127.0.0.1:4123", Body: map[string]any{"valid": true}},
		},
	})

	if err := drv.OpenSession(context.Background(), "sess-1"); err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	if err := drv.CloseSession(context.Background(), "sess-1"); err != nil {
		t.Fatalf("CloseSession failed: %v", err)
	}

	if len(calls) != 4 {
		t.Fatalf("expected 4 CLI calls (open, 2 routes, close), got %d", len(calls))
	}

	// Call 0: pre-nav open with --session, --allowed-domains, --json before subcommand
	if sid, ok := argValue(calls[0].args, "--session"); !ok || sid != "sess-1" {
		t.Fatalf("expected --session sess-1 in %v", calls[0].args)
	}
	if dom, ok := argValue(calls[0].args, "--allowed-domains"); !ok || dom != "127.0.0.1" {
		t.Fatalf("expected --allowed-domains 127.0.0.1 in %v", calls[0].args)
	}
	if !hasArg(calls[0].args, "--json") {
		t.Fatalf("expected --json flag in %v", calls[0].args)
	}
	if calls[0].args[len(calls[0].args)-1] != "open" {
		t.Fatalf("expected --json before subcommand open in %v", calls[0].args)
	}

	// Call 1: abort route
	if !hasArg(calls[1].args, "--abort") || !hasArg(calls[1].args, "--resource-type") {
		t.Fatalf("expected --abort and --resource-type in %v", calls[1].args)
	}

	// Call 2: fulfill route (--body + --allow-origin, without unsupported --status)
	if !hasArg(calls[2].args, "--body") || !hasArg(calls[2].args, "--allow-origin") || hasArg(calls[2].args, "--status") {
		t.Fatalf("unexpected fulfill route args: %v", calls[2].args)
	}

	// Call 3: close
	if !hasArg(calls[3].args, "close") {
		t.Fatalf("expected close command in %v", calls[3].args)
	}

	aborted := drv.AbortedMockPatterns()
	if len(aborted) != 1 || aborted[0] != "**/analytics/**" {
		t.Fatalf("expected aborted pattern tracked, got %v", aborted)
	}
}

func TestMultiLocatorResolutionPrimaryAndFallback(t *testing.T) {
	t.Run("primary_role_ref_match", func(t *testing.T) {
		var calls [][]string
		drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
			calls = append(calls, args)
			if hasArg(args, "open") {
				return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
			}
			if hasArg(args, "snapshot") {
				return CommandOutput{Stdout: `{"success":true,"data":{"refs":{"e4":{"role":"button","name":"Apply"}}}}`}, nil
			}
			if hasArg(args, "click") && hasArg(args, "@e4") {
				return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
			}
			t.Fatalf("unexpected command: %v", args)
			return CommandOutput{}, nil
		}))
		_ = drv.OpenSession(context.Background(), "s-role")

		exact := true
		res, err := drv.ExecuteStep(context.Background(), spec.Step{
			ID:     "step_apply",
			Action: "click",
			Target: &spec.Target{
				Primary:   spec.Locator{By: "role", Role: "button", Name: "Apply", Exact: &exact},
				Fallbacks: []spec.Locator{{By: "testid", Value: "apply-promo-btn"}},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteStep error: %v", err)
		}
		if !res.OK || res.MatchedBy != "primary" {
			t.Fatalf("expected OK with primary match, got %+v", res)
		}
	})

	t.Run("stale_primary_falls_back_to_testid", func(t *testing.T) {
		drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
			if hasArg(args, "snapshot") {
				return CommandOutput{Stdout: `{"success":true,"data":{"refs":{"e4":{"role":"button","name":"Apply"}}}}`}, nil
			}
			if hasArg(args, "find") {
				return CommandOutput{
					ExitCode: 1,
					Stdout:   `{"success":false,"error":"1 element has role \"button\", but none match name \"Apply Old Label\". Names seen: \"Apply\""}`,
				}, nil
			}
			if hasArg(args, "get") && hasArg(args, "count") {
				return CommandOutput{Stdout: `{"success":true,"data":{"count":1}}`}, nil
			}
			if hasArg(args, "click") && hasArg(args, `[data-testid="apply-promo-btn"]`) {
				return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}))
		_ = drv.OpenSession(context.Background(), "s-fb")

		exact := true
		res, err := drv.ExecuteStep(context.Background(), spec.Step{
			ID:     "step_fb",
			Action: "click",
			Target: &spec.Target{
				Primary: spec.Locator{By: "role", Role: "button", Name: "Apply Old Label", Exact: &exact},
				Fallbacks: []spec.Locator{
					{By: "testid", Value: "apply-promo-btn"},
					{By: "css", Value: "#promo-apply-btn"},
				},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteStep error: %v", err)
		}
		if !res.OK || res.MatchedBy != "fallback[0]" {
			t.Fatalf("expected fallback[0] match, got %+v", res)
		}
		if len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0].Error, `Names seen: "Apply"`) {
			t.Fatalf("expected preserved diagnostic attempt, got %+v", res.Attempts)
		}
	})

	t.Run("all_locators_exhausted_returns_ASY_RUN_LOCATOR", func(t *testing.T) {
		drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
			if hasArg(args, "snapshot") {
				return CommandOutput{Stdout: `{"success":true,"data":{"refs":{}}}`}, nil
			}
			if hasArg(args, "get") && hasArg(args, "count") {
				return CommandOutput{Stdout: `{"success":true,"data":{"count":0}}`}, nil
			}
			if hasArg(args, "find") {
				return CommandOutput{ExitCode: 1, Stdout: `{"success":false,"error":"no element found"}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}))
		_ = drv.OpenSession(context.Background(), "s-exhaust")

		res, err := drv.ExecuteStep(context.Background(), spec.Step{
			ID:     "step_missing",
			Action: "click",
			Target: &spec.Target{
				Primary:   spec.Locator{By: "testid", Value: "missing-1"},
				Fallbacks: []spec.Locator{{By: "label", Value: "Missing Label"}},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteStep error: %v", err)
		}
		if res.OK || res.ErrorCode != "ASY-RUN-LOCATOR" || !IsSafeToAutoRetry(res.Disposition) {
			t.Fatalf("expected ASY-RUN-LOCATOR with safe retry, got %+v", res)
		}
		if len(res.Attempts) != 2 {
			t.Fatalf("expected 2 failed attempts, got %d", len(res.Attempts))
		}
	})
}

func TestSafeRetryGuardsADR005(t *testing.T) {
	t.Run("outcome_unknown_stops_fallback_and_forbids_blind_retry", func(t *testing.T) {
		var calls [][]string
		drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
			calls = append(calls, args)
			if hasArg(args, "snapshot") {
				return CommandOutput{Stdout: `{"success":true,"data":{"refs":{}}}`}, nil
			}
			if hasArg(args, "get") && hasArg(args, "count") {
				return CommandOutput{Stdout: `{"success":true,"data":{"count":1}}`}, nil
			}
			if hasArg(args, "click") {
				return CommandOutput{ExitCode: 1, TimedOut: true, Stdout: `{"success":false,"error":"outcome_unknown: navigation may have started"}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}))
		_ = drv.OpenSession(context.Background(), "s-unknown")
		calls = nil

		res, err := drv.ExecuteStep(context.Background(), spec.Step{
			ID:     "step_pay",
			Action: "click",
			Target: &spec.Target{
				Primary:   spec.Locator{By: "testid", Value: "pay-btn"},
				Fallbacks: []spec.Locator{{By: "css", Value: "#pay-btn"}},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteStep error: %v", err)
		}
		if res.OK || !res.Disposition.OutcomeUnknown || res.Disposition.Retry != RetryUnknown {
			t.Fatalf("expected OutcomeUnknown + RetryUnknown, got %+v", res)
		}
		if IsSafeToAutoRetry(res.Disposition) {
			t.Fatalf("IsSafeToAutoRetry must return false on outcome_unknown")
		}
		// Must have stopped before trying fallback[0] (#pay-btn)
		for _, c := range calls {
			if hasArg(c, "#pay-btn") {
				t.Fatalf("fallback #pay-btn should NOT have been attempted after outcome_unknown")
			}
		}
	})

	t.Run("classify_stale_ref_and_policy_denied", func(t *testing.T) {
		code, disp := ClassifyDriverError("click", 1, "STALE_REF: ref @e4 expired", false)
		if code != "ASY-RUN-LOCATOR" || !IsSafeToAutoRetry(disp) {
			t.Fatalf("expected ASY-RUN-LOCATOR + safe retry for STALE_REF, got %s %+v", code, disp)
		}

		pCode, pDisp := ClassifyDriverError("open", 1, "POLICY_DENIED: domain not allowed", false)
		if pCode != "ASY-DRV-POLICY" || IsSafeToAutoRetry(pDisp) || pDisp.Retry != RetryUnsafe {
			t.Fatalf("expected ASY-DRV-POLICY + unsafe retry, got %s %+v", pCode, pDisp)
		}
	})
}

func TestWebProbeMethods(t *testing.T) {
	drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
		switch {
		case hasArg(args, "wait"):
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		case hasArg(args, "get") && hasArg(args, "url"):
			return CommandOutput{Stdout: `{"success":true,"data":{"url":"http://127.0.0.1:4123/cart"}}`}, nil
		case hasArg(args, "get") && hasArg(args, "count"):
			return CommandOutput{Stdout: `{"success":true,"data":{"count":1}}`}, nil
		case hasArg(args, "get") && hasArg(args, "text"):
			return CommandOutput{Stdout: `{"success":true,"data":{"text":"$19.20"}}`}, nil
		case hasArg(args, "is") && hasArg(args, "visible"):
			return CommandOutput{Stdout: `{"success":true,"data":{"visible":true}}`}, nil
		case hasArg(args, "network") && hasArg(args, "requests"):
			return CommandOutput{Stdout: `{"success":true,"data":{"requests":[{"requestId":"r1","method":"POST","url":"http://127.0.0.1:4123/api/v2/promo/preview","status":200}]}}`}, nil
		case hasArg(args, "console"):
			return CommandOutput{Stdout: `{"success":true,"data":{"messages":[{"type":"log","text":"ok"}]}}`}, nil
		case hasArg(args, "errors"):
			return CommandOutput{Stdout: `{"success":true,"data":{"errors":[]}}`}, nil
		default:
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}
	}))
	_ = drv.OpenSession(context.Background(), "s-probe")

	ctx := context.Background()
	u, matched, err := drv.WaitForURL(ctx, "**/cart*", time.Second)
	if err != nil || !matched || u != "http://127.0.0.1:4123/cart" {
		t.Fatalf("WaitForURL unexpected: u=%q matched=%v err=%v", u, matched, err)
	}
	txt, err := drv.ElementText(ctx, spec.Target{Primary: spec.Locator{By: "testid", Value: "cart-total"}})
	if err != nil || txt != "$19.20" {
		t.Fatalf("ElementText unexpected: txt=%q err=%v", txt, err)
	}
	vis, err := drv.ElementVisible(ctx, spec.Target{Primary: spec.Locator{By: "testid", Value: "discount-badge"}})
	if err != nil || !vis {
		t.Fatalf("ElementVisible unexpected: vis=%v err=%v", vis, err)
	}
	reqs, err := drv.NetworkRequests(ctx, "/api/v2/promo/preview", "POST")
	if err != nil || len(reqs) != 1 || reqs[0].Status == nil || *reqs[0].Status != 200 {
		t.Fatalf("NetworkRequests unexpected: %+v err=%v", reqs, err)
	}
	msgs, err := drv.ConsoleMessages(ctx)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "ok" {
		t.Fatalf("ConsoleMessages unexpected: %+v err=%v", msgs, err)
	}
	errs, err := drv.PageErrors(ctx)
	if err != nil || len(errs) != 0 {
		t.Fatalf("PageErrors unexpected: %+v err=%v", errs, err)
	}
}

func TestEvidenceCaptureMethods(t *testing.T) {
	var calls [][]string
	drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
		calls = append(calls, args)
		switch {
		case hasArg(args, "diff") && hasArg(args, "snapshot"):
			if hasArg(args, "-i") {
				t.Fatalf("diff snapshot must NOT pass -i (unsupported by agent-browser@0.43.0): %v", args)
			}
			if !hasArg(args, "-c") || !hasArg(args, "--baseline") {
				t.Fatalf("diff snapshot expected -c --baseline, got %v", args)
			}
			return CommandOutput{Stdout: `{"success":true,"data":{"diff":"+ button \"Apply Discount\""}}`}, nil
		case hasArg(args, "snapshot") && hasArg(args, "-c"):
			return CommandOutput{Stdout: `{"success":true,"data":{"snapshot":"- button \"Apply\""}}`}, nil
		case hasArg(args, "get") && hasArg(args, "count"):
			return CommandOutput{Stdout: `{"success":true,"data":{"count":1}}`}, nil
		case hasArg(args, "get") && hasArg(args, "box"):
			return CommandOutput{Stdout: `{"success":true,"data":{"box":{"x":120,"y":240,"width":180,"height":36}}}`}, nil
		case hasArg(args, "eval"):
			return CommandOutput{Stdout: `{"success":true,"data":{"result":2}}`}, nil
		default:
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}
	}))
	_ = drv.OpenSession(context.Background(), "s-evid")
	calls = nil

	ctx := context.Background()
	if err := drv.StartHAR(ctx); err != nil {
		t.Fatalf("StartHAR: %v", err)
	}
	if err := drv.StopHAR(ctx, "/tmp/raw.har"); err != nil {
		t.Fatalf("StopHAR: %v", err)
	}
	snap, err := drv.CompactSnapshot(ctx)
	if err != nil || !strings.Contains(snap, "Apply") {
		t.Fatalf("CompactSnapshot unexpected: %q err=%v", snap, err)
	}
	diff, err := drv.DiffSnapshot(ctx, "/tmp/before.txt")
	if err != nil || !strings.Contains(diff, "Apply Discount") {
		t.Fatalf("DiffSnapshot unexpected: %q err=%v", diff, err)
	}
	box, ok, err := drv.ElementBox(ctx, spec.Target{Primary: spec.Locator{By: "testid", Value: "secret-pin"}})
	if err != nil || !ok || box.Width != 180 {
		t.Fatalf("ElementBox unexpected: %+v ok=%v err=%v", box, ok, err)
	}
	scale, err := drv.ViewportScale(ctx)
	if err != nil || scale != 2.0 {
		t.Fatalf("ViewportScale unexpected: %v err=%v", scale, err)
	}
	if len(calls) < 6 {
		t.Fatalf("expected >= 6 capture calls, got %d", len(calls))
	}
}

func TestExtendedWebProbeMethods(t *testing.T) {
	var seenArgs [][]string
	drv := NewBrowserDriver(WithCommandRunner(func(ctx context.Context, binary string, args []string, env []string) (CommandOutput, error) {
		seenArgs = append(seenArgs, args)
		switch {
		case hasArg(args, "get") && hasArg(args, "count"):
			return CommandOutput{Stdout: `{"success":true,"data":{"count":1}}`}, nil
		case hasArg(args, "is") && hasArg(args, "enabled"):
			return CommandOutput{Stdout: `{"success":true,"data":{"enabled":true}}`}, nil
		case hasArg(args, "is") && hasArg(args, "checked"):
			return CommandOutput{Stdout: `{"success":true,"data":{"checked":true}}`}, nil
		case hasArg(args, "a11y"):
			return CommandOutput{Stdout: `{"success":true,"data":{"violations":[{"id":"color-contrast","impact":"serious","description":"Insufficient contrast","nodes":[{"html":"<button>"}]}]}}`}, nil
		case hasArg(args, "diff") && hasArg(args, "screenshot"):
			return CommandOutput{Stdout: `{"success":true,"data":{"mismatchRatio":0.015,"mismatchedPixels":142,"diffPath":"/tmp/diff.png"}}`}, nil
		default:
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}
	}))
	_ = drv.OpenSession(context.Background(), "s-ext-probe")
	seenArgs = nil

	ctx := context.Background()
	tgt := spec.Target{Primary: spec.Locator{By: "testid", Value: "agree-cb"}}

	enabled, err := drv.ElementEnabled(ctx, tgt)
	if err != nil || !enabled {
		t.Fatalf("ElementEnabled unexpected: enabled=%v err=%v", enabled, err)
	}
	checked, err := drv.ElementChecked(ctx, tgt)
	if err != nil || !checked {
		t.Fatalf("ElementChecked unexpected: checked=%v err=%v", checked, err)
	}
	violations, err := drv.A11yViolations(ctx)
	if err != nil || len(violations) != 1 || violations[0].ID != "color-contrast" || violations[0].Nodes != 1 {
		t.Fatalf("A11yViolations unexpected: %+v err=%v", violations, err)
	}
	diffRes, err := drv.DiffScreenshot(ctx, "/tmp/baseline.png", 0.02)
	if err != nil || diffRes.MismatchRatio != 0.015 || diffRes.MismatchedPixels != 142 || diffRes.DiffPath != "/tmp/diff.png" {
		t.Fatalf("DiffScreenshot unexpected: %+v err=%v", diffRes, err)
	}
	if len(seenArgs) < 4 {
		t.Fatalf("expected extended probe commands, got %d", len(seenArgs))
	}
}

func TestBrowserDriverWebVitalsAndHybridDelegation(t *testing.T) {
	t.Run("nested_vitals_envelope", func(t *testing.T) {
		var sawVitalsJSON bool
		drv := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			if hasArg(args, "vitals") && hasArg(args, "--json") {
				sawVitalsJSON = true
				return CommandOutput{Stdout: `{"success":true,"data":{"vitals":{"lcp":1420.5,"cls":0.04,"ttfb":180,"fcp":950,"inp":75}}}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}))
		_ = drv.OpenSession(context.Background(), "s-vitals")
		v, err := drv.WebVitals(context.Background())
		if err != nil {
			t.Fatalf("WebVitals error: %v", err)
		}
		if !sawVitalsJSON {
			t.Fatal("expected vitals --json invocation")
		}
		if v.LCP == nil || *v.LCP != 1420.5 || v.CLS == nil || *v.CLS != 0.04 || v.TTFB == nil || *v.TTFB != 180 || v.FCP == nil || *v.FCP != 950 || v.INP == nil || *v.INP != 75 {
			t.Fatalf("unexpected WebVitals: %+v", v)
		}
	})

	t.Run("flat_envelope_and_hybrid_bridge", func(t *testing.T) {
		webDrv := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			if hasArg(args, "vitals") {
				return CommandOutput{Stdout: `{"success":true,"data":{"lcp":2100,"CLS":0.09}}`}, nil
			}
			return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
		}))
		deskDrv := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, _ []string, _ []string) (CommandOutput, error) {
			return CommandOutput{Stdout: `{"ok":true}`}, nil
		}))
		bridge := NewHybridElectronBridge(deskDrv, webDrv)
		v, err := bridge.WebVitals(context.Background())
		if err != nil {
			t.Fatalf("bridge WebVitals error: %v", err)
		}
		if v.LCP == nil || *v.LCP != 2100 || v.CLS == nil || *v.CLS != 0.09 || v.TTFB != nil {
			t.Fatalf("unexpected bridge WebVitals: %+v", v)
		}
	})
}
