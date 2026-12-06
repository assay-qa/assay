package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/spec"
)

func TestProductionContainmentAllowedDomains(t *testing.T) {
	ctx := context.Background()

	t.Run("browser_and_desktop_reject_empty_allowedDomains_in_production", func(t *testing.T) {
		browserCalled := false
		b := NewBrowserDriver(WithCommandRunner(func(context.Context, string, []string, []string) (CommandOutput, error) {
			browserCalled = true
			return CommandOutput{Stdout: `{"success":true}`}, nil
		}))
		b.ConfigureSession(SessionConfig{Env: "production"})
		err := b.OpenSession(ctx, "prod_web_1")
		var polErr *PolicyError
		if !errors.As(err, &polErr) || polErr.Code != ErrCodeDriverPolicy {
			t.Fatalf("expected PolicyError ASY-DRV-POLICY from BrowserDriver.OpenSession, got %v", err)
		}
		if browserCalled {
			t.Fatalf("agent-browser CLI must not be invoked when production allowlist is missing")
		}

		if cErr := b.ConnectCDP(ctx, "prod_web_cdp", 9222); !errors.As(cErr, &polErr) || polErr.Code != ErrCodeDriverPolicy {
			t.Fatalf("expected PolicyError ASY-DRV-POLICY from BrowserDriver.ConnectCDP, got %v", cErr)
		}

		deskCalled := false
		d := NewDesktopDriver(WithDesktopCommandRunner(func(context.Context, string, []string, []string) (CommandOutput, error) {
			deskCalled = true
			return CommandOutput{Stdout: `{"ok":true}`}, nil
		}))
		d.ConfigureSession(SessionConfig{Env: "production"})
		err = d.OpenSession(ctx, "prod_desk_1")
		if !errors.As(err, &polErr) || polErr.Code != ErrCodeDriverPolicy {
			t.Fatalf("expected PolicyError ASY-DRV-POLICY from DesktopDriver.OpenSession, got %v", err)
		}
		if deskCalled {
			t.Fatalf("agent-desktop CLI must not be invoked when production allowlist is missing")
		}
	})

	t.Run("validate_url_allowed_handles_exact_wildcard_and_disallowed_schemes", func(t *testing.T) {
		allow := []string{"app.example.com", "*.staging.example.org"}
		if pErr := ValidateURLAllowed("https://app.example.com/dashboard", allow); pErr != nil {
			t.Fatalf("expected exact domain match to pass, got %v", pErr)
		}
		if pErr := ValidateURLAllowed("https://api.staging.example.org/health", allow); pErr != nil {
			t.Fatalf("expected wildcard subdomain to pass, got %v", pErr)
		}
		if pErr := ValidateURLAllowed("https://evil.com/phish", allow); pErr == nil || pErr.Code != ErrCodeDriverPolicy {
			t.Fatalf("expected disallowed domain to fail with ASY-DRV-POLICY, got %v", pErr)
		}
		if pErr := ValidateURLAllowed("javascript:alert(1)", allow); pErr == nil || pErr.Code != ErrCodeDriverPolicy {
			t.Fatalf("expected javascript scheme to fail with ASY-DRV-POLICY, got %v", pErr)
		}
	})
}

func TestActionPolicyWebMutatingAndEvalBlocked(t *testing.T) {
	ctx := context.Background()

	policyFile := filepath.Join(t.TempDir(), "prod-policy.json")
	if err := os.WriteFile(policyFile, []byte(`{"name":"custom-prod-ro","readOnly":true,"requireAllowedDomains":true,"deniedActions":["eval","fill","click","upload","download","flow_write"]}`), 0o600); err != nil {
		t.Fatalf("write policy file: %v", err)
	}
	parsedPol, err := ParseActionPolicy(policyFile)
	if err != nil {
		t.Fatalf("ParseActionPolicy file: %v", err)
	}

	var recordedArgs [][]string
	b := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
		recordedArgs = append(recordedArgs, append([]string(nil), args...))
		return CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
	}))
	b.ConfigureSession(SessionConfig{
		Env:            "production",
		BaseURL:        "https://app.example.com",
		AllowedDomains: []string{"app.example.com"},
		ActionPolicy:   parsedPol,
	})

	if err := b.OpenSession(ctx, "prod_ro_1"); err != nil {
		t.Fatalf("OpenSession with allowlist: %v", err)
	}

	// Verify --action-policy <file> and --allowed-domains forwarded to CLI args.
	if len(recordedArgs) != 1 || !containsSlicePair(recordedArgs[0], "--action-policy", policyFile) || !containsSlicePair(recordedArgs[0], "--allowed-domains", "app.example.com") {
		t.Fatalf("expected --action-policy and --allowed-domains flags, got %+v", recordedArgs)
	}

	// Read-only navigation & wait succeed.
	for _, st := range []spec.Step{
		{ID: "s_open", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "{{BASE_URL}}/orders"}},
		{ID: "s_wait", DriverTarget: "web", Action: "wait", Input: &spec.StepInput{Value: "200"}},
		{ID: "s_reload", DriverTarget: "web", Action: "reload"},
	} {
		res, execErr := b.ExecuteStep(ctx, st)
		if execErr != nil || !res.OK {
			t.Fatalf("expected read-only step %s (%s) to pass, got res=%+v err=%v", st.ID, st.Action, res, execErr)
		}
	}

	// Out-of-allowlist navigation blocked pre-dispatch.
	callsBeforeBlocked := len(recordedArgs)
	evilRes, execErr := b.ExecuteStep(ctx, spec.Step{
		ID:           "s_evil_nav",
		DriverTarget: "web",
		Action:       "open",
		Input:        &spec.StepInput{URL: "https://evil.example.net/steal"},
	})
	if execErr != nil {
		t.Fatalf("unexpected err on disallowed nav: %v", execErr)
	}
	if evilRes.OK || evilRes.ErrorCode != ErrCodeDriverPolicy || len(recordedArgs) != callsBeforeBlocked {
		t.Fatalf("expected disallowed domain to block pre-dispatch with ASY-DRV-POLICY, got res=%+v calls=%d->%d", evilRes, callsBeforeBlocked, len(recordedArgs))
	}

	// Mutating & eval verbs blocked prior to CLI dispatch.
	blockedSteps := []spec.Step{
		{ID: "s_eval", DriverTarget: "web", Action: "eval", Input: &spec.StepInput{Value: "document.cookie"}},
		{ID: "s_fill", DriverTarget: "web", Action: "fill", Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "email"}}, Input: &spec.StepInput{Value: "a@b.com"}},
		{ID: "s_click", DriverTarget: "web", Action: "click", Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "submit"}}},
		{ID: "s_upload", DriverTarget: "web", Action: "upload", Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "file"}}, Input: &spec.StepInput{Value: "/tmp/x"}},
		{ID: "s_download", DriverTarget: "web", Action: "download", Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "dl"}}},
		{ID: "s_flow", DriverTarget: "web", Action: "flow_write", Input: &spec.StepInput{Value: "x"}},
		{ID: "s_press", DriverTarget: "web", Action: "press", Input: &spec.StepInput{Value: "Enter"}},
	}
	for _, st := range blockedSteps {
		before := len(recordedArgs)
		res, sErr := b.ExecuteStep(ctx, st)
		if sErr != nil {
			t.Fatalf("step %s unexpected error: %v", st.ID, sErr)
		}
		if res.OK || res.ErrorCode != ErrCodeDriverPolicy || IsSafeToAutoRetry(res.Disposition) {
			t.Fatalf("step %s (%s) must be blocked as ASY-DRV-POLICY unsafe, got %+v", st.ID, st.Action, res)
		}
		if len(recordedArgs) != before {
			t.Fatalf("step %s (%s) dispatched to CLI despite policy denial", st.ID, st.Action)
		}
	}
}

func TestActionPolicyDesktopDestructiveShortcutsAndReadOnlyBlocked(t *testing.T) {
	ctx := context.Background()

	t.Run("destructive_shortcuts_blocked_prior_to_dispatch", func(t *testing.T) {
		var cliCalls int
		d := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			cliCalls++
			return CommandOutput{Stdout: `{"ok":true}`}, nil
		}))
		d.ConfigureSession(SessionConfig{
			ActionPolicy: &ActionPolicy{
				Name:                      "desktop-shortcut-guard",
				BlockDestructiveShortcuts: true,
				DeniedShortcuts:           []string{"Cmd+Option+K"},
			},
		})

		for _, shortcut := range []string{"cmd+q", "Command + Q", "Alt+F4", "ctrl+w", "Cmd+Delete", "Ctrl+Alt+Delete", "cmd+alt+k"} {
			before := cliCalls
			res, err := d.ExecuteStep(ctx, spec.Step{
				ID:           "s_shortcut_" + strings.ReplaceAll(shortcut, " ", ""),
				DriverTarget: "desktop",
				Action:       "press",
				Input:        &spec.StepInput{Value: shortcut},
			})
			if err != nil {
				t.Fatalf("shortcut %q unexpected err: %v", shortcut, err)
			}
			if res.OK || res.ErrorCode != ErrCodeDriverPolicy || IsSafeToAutoRetry(res.Disposition) {
				t.Fatalf("expected destructive shortcut %q to be blocked with ASY-DRV-POLICY, got %+v", shortcut, res)
			}
			if cliCalls != before {
				t.Fatalf("destructive shortcut %q invoked CLI unexpectedly", shortcut)
			}
		}

		// Non-destructive shortcut succeeds.
		res, err := d.ExecuteStep(ctx, spec.Step{
			ID:           "s_find",
			DriverTarget: "desktop",
			Action:       "press",
			Input:        &spec.StepInput{Value: "Cmd+F"},
		})
		if err != nil || !res.OK {
			t.Fatalf("expected benign shortcut Cmd+F to succeed, got res=%+v err=%v", res, err)
		}
	})

	t.Run("production_read_only_allows_snapshot_blocks_mutations", func(t *testing.T) {
		var cliCalls int
		d := NewDesktopDriver(WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			cliCalls++
			return CommandOutput{Stdout: `{"ok":true,"data":{"elements":[{"ref":"@w1","role":"window","name":"AcmeNotes"}]}}`}, nil
		}))
		d.ConfigureSession(SessionConfig{
			Env:            "production",
			AllowedDomains: []string{"app.example.com"},
			AppName:        "AcmeNotes",
		})

		snapRes, err := d.ExecuteStep(ctx, spec.Step{ID: "s_snap", DriverTarget: "desktop", Action: "snapshot"})
		if err != nil || !snapRes.OK {
			t.Fatalf("expected desktop snapshot to pass in production read-only mode, got res=%+v err=%v", snapRes, err)
		}

		for _, act := range []string{"set_value", "click", "type"} {
			before := cliCalls
			res, sErr := d.ExecuteStep(ctx, spec.Step{
				ID:           "s_mut_" + act,
				DriverTarget: "desktop",
				Action:       act,
				Target:       &spec.Target{Primary: spec.Locator{By: "desktop_role_name", Role: "button", Name: "Delete"}},
				Input:        &spec.StepInput{Value: "x"},
			})
			if sErr != nil {
				t.Fatalf("action %s unexpected err: %v", act, sErr)
			}
			if res.OK || res.ErrorCode != ErrCodeDriverPolicy || cliCalls != before {
				t.Fatalf("expected mutating desktop action %s blocked pre-dispatch with ASY-DRV-POLICY, got res=%+v", act, res)
			}
		}
	})
}

func TestParseActionPolicy(t *testing.T) {
	if pol, err := ParseActionPolicy(""); err != nil || pol != nil {
		t.Fatalf("expected nil,nil for empty policy, got pol=%+v err=%v", pol, err)
	}
	ro, err := ParseActionPolicy("read-only")
	if err != nil || ro == nil || !ro.ReadOnly || !ro.RequireAllowedDomains || !ro.BlockDestructiveShortcuts {
		t.Fatalf("expected read-only preset, got %+v err=%v", ro, err)
	}
	inline, err := ParseActionPolicy(`{"name":"no-eval","deniedActions":["eval"]}`)
	if err != nil || inline == nil || inline.Name != "no-eval" || len(inline.DeniedActions) != 1 {
		t.Fatalf("expected inline policy, got %+v err=%v", inline, err)
	}
	if _, err := ParseActionPolicy("/nonexistent/policy-file.json"); err == nil || !strings.Contains(err.Error(), ErrCodeDriverPolicy) {
		t.Fatalf("expected ASY-DRV-POLICY error on missing file, got %v", err)
	}
}

func TestSRS005AuthProfileIsolationAndParity(t *testing.T) {
	ctx := context.Background()

	t.Run("allowed_domains_auto_selects_auth_login_over_state_and_emits_guidance", func(t *testing.T) {
		var recorded [][]string
		b := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			recorded = append(recorded, append([]string(nil), args...))
			return CommandOutput{Stdout: `{"success":true,"data":{"loggedIn":true}}`}, nil
		}))
		b.ConfigureSession(SessionConfig{
			Env:            "staging",
			AllowedDomains: []string{"app.example.com"},
			AuthProfile:    "customer-standard",
			AuthStatePath:  ".assay/state.json",
		})
		if err := b.OpenSession(ctx, "auth_parity_1"); err != nil {
			t.Fatalf("OpenSession auto-fallback failed: %v", err)
		}
		res := b.AuthResolution()
		if res.Strategy != AuthStrategyAuthLogin || !res.FellBackToAuth || res.Profile != "customer-standard" {
			t.Fatalf("unexpected AuthResolution: %+v", res)
		}
		if !strings.Contains(res.Guidance, "auth login customer-standard") || !strings.Contains(res.Guidance, "--allowed-domains") {
			t.Fatalf("expected clear SRS-005 guidance, got %q", res.Guidance)
		}
		if len(recorded) != 2 {
			t.Fatalf("expected 2 CLI calls (open + auth login), got %d (%+v)", len(recorded), recorded)
		}
		for _, call := range recorded {
			joined := strings.Join(call, " ")
			if strings.Contains(joined, "--state") {
				t.Fatalf("must never pass --state alongside --allowed-domains: %q", joined)
			}
		}
		if !strings.Contains(strings.Join(recorded[0], " "), "--allowed-domains app.example.com") {
			t.Fatalf("expected --allowed-domains on open, got %v", recorded[0])
		}
		if !strings.Contains(strings.Join(recorded[1], " "), "auth login customer-standard") {
			t.Fatalf("expected auth login customer-standard, got %v", recorded[1])
		}
	})

	t.Run("defer_auth_login_to_step_skips_duplicate_open_login", func(t *testing.T) {
		var recorded [][]string
		b := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			recorded = append(recorded, append([]string(nil), args...))
			return CommandOutput{Stdout: `{"success":true}`}, nil
		}))
		b.ConfigureSession(SessionConfig{
			AllowedDomains:       []string{"app.example.com"},
			AuthProfile:          "customer-standard",
			DeferAuthLoginToStep: true,
		})
		if err := b.OpenSession(ctx, "auth_defer_1"); err != nil {
			t.Fatalf("OpenSession deferred failed: %v", err)
		}
		if len(recorded) != 1 {
			t.Fatalf("expected only open call when DeferAuthLoginToStep=true, got %+v", recorded)
		}
	})

	t.Run("allowed_domains_rejects_state_without_vault_profile_and_explicit_state_mode_and_browser_profile", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  SessionConfig
		}{
			{
				name: "state_only_with_allowed_domains",
				cfg: SessionConfig{
					AllowedDomains: []string{"app.example.com"},
					AuthStatePath:  ".assay/state.json",
				},
			},
			{
				name: "explicit_state_mode_with_allowed_domains",
				cfg: SessionConfig{
					AllowedDomains: []string{"app.example.com"},
					AuthProfile:    "customer-standard",
					AuthStatePath:  ".assay/state.json",
					AuthMode:       "state",
				},
			},
			{
				name: "json_path_in_authProfile_with_allowed_domains",
				cfg: SessionConfig{
					AllowedDomains: []string{"app.example.com"},
					AuthProfile:    "./auth/customer.json",
				},
			},
			{
				name: "browser_profile_with_allowed_domains",
				cfg: SessionConfig{
					AllowedDomains: []string{"app.example.com"},
					BrowserProfile: "Default",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				called := false
				b := NewBrowserDriver(WithCommandRunner(func(context.Context, string, []string, []string) (CommandOutput, error) {
					called = true
					return CommandOutput{Stdout: `{"success":true}`}, nil
				}))
				b.ConfigureSession(tc.cfg)
				err := b.OpenSession(ctx, "auth_conflict")
				var polErr *PolicyError
				if !errors.As(err, &polErr) || polErr.Code != ErrCodeDriverPolicy {
					t.Fatalf("expected *PolicyError (%s), got %v", ErrCodeDriverPolicy, err)
				}
				if called {
					t.Fatalf("driver CLI must not execute on SRS-005 auth/domain conflict")
				}
			})
		}
	})

	t.Run("state_without_allowed_domains_passes_state_flag", func(t *testing.T) {
		var recorded [][]string
		b := NewBrowserDriver(WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (CommandOutput, error) {
			recorded = append(recorded, append([]string(nil), args...))
			return CommandOutput{Stdout: `{"success":true}`}, nil
		}))
		b.ConfigureSession(SessionConfig{
			AuthStatePath: ".assay/state.json",
		})
		if err := b.OpenSession(ctx, "auth_state_ok"); err != nil {
			t.Fatalf("OpenSession state failed: %v", err)
		}
		if len(recorded) != 1 || !containsSlicePair(recorded[0], "--state", ".assay/state.json") {
			t.Fatalf("expected --state .assay/state.json on open, got %+v", recorded)
		}
	})
}
