package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/verifier"
)

func writePolicyTestSpec(t *testing.T, dir, name string, sp spec.TestSpec) string {
	t.Helper()
	raw, err := json.MarshalIndent(sp, "", "  ")
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, append(raw, '\n'), 0o600); err != nil {
		t.Fatalf("write spec %s: %v", p, err)
	}
	return p
}

func TestRunProductionRequiresAllowedDomains(t *testing.T) {
	tmpDir := t.TempDir()
	specPath := writePolicyTestSpec(t, tmpDir, "safe.assay.json", spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "tst_prod_ro_01",
		Title:     "Read only status check",
		Driver:    "web",
		Metadata:  &spec.Metadata{ReadOnlySafe: true},
		Steps: []spec.Step{
			{ID: "s1", Order: 1, Intent: "Open status", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "https://app.example.com/status"}},
		},
	})

	deps := Dependencies{
		RunnerFactory: func(RunConfig) (runner.Runner, error) {
			t.Fatal("RunnerFactory must not be called when --env production lacks --allowed-domains")
			return nil, nil
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"run", "--env", "production", "--json", specPath}, &out, &errBuf, deps)
	if code != ExitConfigOrInfra {
		t.Fatalf("expected ExitConfigOrInfra (%d), got %d (out=%s err=%s)", ExitConfigOrInfra, code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), driver.ErrCodeDriverPolicy) || !strings.Contains(errBuf.String(), driver.ErrCodeDriverPolicy) {
		t.Fatalf("expected ASY-DRV-POLICY in JSON and stderr, got out=%q err=%q", out.String(), errBuf.String())
	}
}

func TestRunProductionRejectsNonReadOnlySafeSpec(t *testing.T) {
	tmpDir := t.TempDir()
	unsafeSpecPath := writePolicyTestSpec(t, tmpDir, "unsafe.assay.json", spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "tst_prod_unsafe_01",
		Title:     "Mutating checkout spec",
		Driver:    "web",
		Metadata:  &spec.Metadata{ReadOnlySafe: false},
		Steps: []spec.Step{
			{ID: "s1", Order: 1, Intent: "Open app", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "https://app.example.com/"}},
		},
	})

	deps := Dependencies{
		RunnerFactory: func(RunConfig) (runner.Runner, error) {
			t.Fatal("RunnerFactory must not be called when spec has metadata.readOnlySafe=false in production")
			return nil, nil
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"run",
		"--env", "production",
		"--allowed-domains", "app.example.com",
		"--json",
		unsafeSpecPath,
	}, &out, &errBuf, deps)
	if code != ExitConfigOrInfra {
		t.Fatalf("expected ExitConfigOrInfra (%d), got %d (out=%s err=%s)", ExitConfigOrInfra, code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), `"ASY-DRV-POLICY"`) || !strings.Contains(out.String(), "readOnlySafe") {
		t.Fatalf("expected ASY-DRV-POLICY readOnlySafe violation in JSON output, got %q", out.String())
	}
}

func TestRunProductionEnforcesActionPolicyEndToEnd(t *testing.T) {
	t.Run("blocks_mutating_web_action_before_cli_dispatch", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := writePolicyTestSpec(t, tmpDir, "ro_with_fill.assay.json", spec.TestSpec{
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_prod_fill_blocked",
			Title:     "Spec marked readOnlySafe but attempts fill",
			Driver:    "web",
			Metadata:  &spec.Metadata{ReadOnlySafe: true},
			Steps: []spec.Step{
				{ID: "s1", Order: 1, Intent: "Open status", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "https://app.example.com/status"}},
				{ID: "s2", Order: 2, Intent: "Fill form", DriverTarget: "web", Action: "fill", Target: &spec.Target{Primary: spec.Locator{By: "testid", Value: "name"}}, Input: &spec.StepInput{Value: "Alice"}},
			},
		})

		var dispatched []string
		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				drv := driver.NewBrowserDriver(
					driver.WithProbeTimeout(20*time.Millisecond),
					driver.WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
						joined := strings.Join(args, " ")
						dispatched = append(dispatched, joined)
						return driver.CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
					}),
				)
				ver := verifier.NewHardVerifier(drv, verifier.HardOptions{PollTimeout: 20 * time.Millisecond})
				return runner.NewDeterministicRunner(drv, ver, runner.Options{
					SessionID:      cfg.SessionID,
					SpecFile:       cfg.SpecFile,
					Env:            cfg.Env,
					BaseURL:        cfg.BaseURL,
					AllowedDomains: cfg.AllowedDomains,
					ActionPolicy:   cfg.ActionPolicy,
					RetryBackoff:   time.Millisecond,
				}), nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--env", "production",
			"--allowed-domains", "app.example.com",
			"--json",
			specPath,
		}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected ExitConfigOrInfra (%d), got %d (out=%s err=%s)", ExitConfigOrInfra, code, out.String(), errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v", err)
		}
		if rep.AbortedSpecs != 1 || len(rep.Results) != 1 || rep.Results[0].ErrorCode != driver.ErrCodeDriverPolicy {
			t.Fatalf("expected 1 aborted spec with ASY-DRV-POLICY, got %+v", rep)
		}
		for _, call := range dispatched {
			if strings.Contains(call, "fill ") {
				t.Fatalf("mutating fill action must not be dispatched to agent-browser CLI, saw: %v", dispatched)
			}
		}
	})

	t.Run("allows_read_only_web_steps_in_production", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := writePolicyTestSpec(t, tmpDir, "ro_ok.assay.json", spec.TestSpec{
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_prod_ro_ok",
			Title:     "Safe read only check",
			Driver:    "web",
			Metadata:  &spec.Metadata{ReadOnlySafe: true},
			Steps: []spec.Step{
				{ID: "s1", Order: 1, Intent: "Open status page", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "https://app.example.com/status"}},
				{ID: "s2", Order: 2, Intent: "Wait briefly", DriverTarget: "web", Action: "wait", Input: &spec.StepInput{Value: "50"}},
			},
		})

		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				drv := driver.NewBrowserDriver(
					driver.WithProbeTimeout(20*time.Millisecond),
					driver.WithCommandRunner(func(context.Context, string, []string, []string) (driver.CommandOutput, error) {
						return driver.CommandOutput{Stdout: `{"success":true,"data":{}}`}, nil
					}),
				)
				ver := verifier.NewHardVerifier(drv, verifier.HardOptions{PollTimeout: 20 * time.Millisecond})
				return runner.NewDeterministicRunner(drv, ver, runner.Options{
					SessionID:      cfg.SessionID,
					SpecFile:       cfg.SpecFile,
					Env:            cfg.Env,
					BaseURL:        cfg.BaseURL,
					AllowedDomains: cfg.AllowedDomains,
					ActionPolicy:   cfg.ActionPolicy,
					RetryBackoff:   time.Millisecond,
				}), nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--env", "production",
			"--allowed-domains", "app.example.com",
			"--json",
			specPath,
		}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected ExitOK (0) for read-only production run, got %d (out=%s err=%s)", code, out.String(), errBuf.String())
		}
	})

	t.Run("action_policy_file_blocks_destructive_desktop_shortcut", func(t *testing.T) {
		tmpDir := t.TempDir()
		polFile := filepath.Join(tmpDir, "desk-policy.json")
		if err := os.WriteFile(polFile, []byte(`{"name":"no-destructive-keys","blockDestructiveShortcuts":true}`), 0o600); err != nil {
			t.Fatalf("write policy file: %v", err)
		}
		specPath := writePolicyTestSpec(t, tmpDir, "desk_shortcut.assay.json", spec.TestSpec{
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_desk_shortcut",
			Title:     "Desktop destructive shortcut blocked",
			Driver:    "desktop",
			Steps: []spec.Step{
				{ID: "s1", Order: 1, Intent: "Quit app shortcut", DriverTarget: "desktop", Action: "press", Input: &spec.StepInput{Value: "Cmd+Q"}},
			},
		})

		pressDispatched := false
		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				drv := driver.NewDesktopDriver(
					driver.WithDesktopProbeTimeout(20*time.Millisecond),
					driver.WithDesktopCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
						if strings.Contains(strings.Join(args, " "), "press ") {
							pressDispatched = true
						}
						return CommandOutputOK(), nil
					}),
				)
				ver := verifier.NewHardVerifier(nil, verifier.HardOptions{DesktopProbe: drv, PollTimeout: 20 * time.Millisecond})
				return runner.NewDeterministicRunner(drv, ver, runner.Options{
					SessionID:    cfg.SessionID,
					SpecFile:     cfg.SpecFile,
					Env:          cfg.Env,
					ActionPolicy: cfg.ActionPolicy,
					RetryBackoff: time.Millisecond,
				}), nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--action-policy", polFile,
			"--json",
			specPath,
		}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected ExitConfigOrInfra (%d), got %d (out=%s err=%s)", ExitConfigOrInfra, code, out.String(), errBuf.String())
		}
		if pressDispatched {
			t.Fatalf("destructive shortcut Cmd+Q must not be dispatched to agent-desktop CLI")
		}
		if !strings.Contains(out.String(), driver.ErrCodeDriverPolicy) {
			t.Fatalf("expected ASY-DRV-POLICY in JSON report, got %q", out.String())
		}
	})
}

func CommandOutputOK() driver.CommandOutput {
	return driver.CommandOutput{Stdout: `{"ok":true}`}
}

func TestRunAuthProfileParityCLI(t *testing.T) {
	t.Run("auth_state_plus_allowed_domains_auto_selects_auth_login_and_surfaces_warning", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := writePolicyTestSpec(t, tmpDir, "auth_parity.assay.json", spec.TestSpec{
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_auth_parity_ok",
			Title:     "Auth profile fallback under allowed-domains",
			Driver:    "web",
			Metadata:  &spec.Metadata{ReadOnlySafe: true},
			Environment: &spec.Environment{
				AllowedDomains: []string{"app.example.com"},
				AuthProfile:    "customer-standard",
				AuthStatePath:  ".assay/state.json",
			},
			Steps: []spec.Step{
				{ID: "s1", Order: 1, Intent: "Open status", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "https://app.example.com/status"}},
			},
		})

		var calls [][]string
		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				drv := driver.NewBrowserDriver(
					driver.WithProbeTimeout(20*time.Millisecond),
					driver.WithCommandRunner(func(_ context.Context, _ string, args []string, _ []string) (driver.CommandOutput, error) {
						calls = append(calls, append([]string(nil), args...))
						return driver.CommandOutput{Stdout: `{"success":true,"data":{"loggedIn":true}}`}, nil
					}),
				)
				ver := verifier.NewHardVerifier(drv, verifier.HardOptions{PollTimeout: 20 * time.Millisecond})
				return runner.NewDeterministicRunner(drv, ver, runner.Options{
					SessionID:      cfg.SessionID,
					SpecFile:       cfg.SpecFile,
					Env:            cfg.Env,
					AllowedDomains: cfg.AllowedDomains,
					AuthStatePath:  cfg.AuthStatePath,
					AuthMode:       cfg.AuthMode,
					RetryBackoff:   time.Millisecond,
				}), nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--env", "production", "--allowed-domains", "app.example.com", "--json", specPath}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected ExitOK (0), got %d (out=%s err=%s)", code, out.String(), errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v", err)
		}
		if !rep.AllPassed || len(rep.Results) != 1 || rep.Results[0].AuthStrategy != string(driver.AuthStrategyAuthLogin) {
			t.Fatalf("expected AuthStrategy=auth_login, got %+v", rep)
		}
		if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "SRS-005 auth parity") {
			t.Fatalf("expected SRS-005 auth parity warning in RunReport.Warnings, got %v", rep.Warnings)
		}
		joinedCalls := make([]string, len(calls))
		for i, c := range calls {
			joinedCalls[i] = strings.Join(c, " ")
			if strings.Contains(joinedCalls[i], "--state") {
				t.Fatalf("must not invoke agent-browser with --state under --allowed-domains: %q", joinedCalls[i])
			}
		}
		if !strings.Contains(strings.Join(joinedCalls, "\n"), "auth login customer-standard") {
			t.Fatalf("expected auth login customer-standard call, got %v", joinedCalls)
		}
	})

	t.Run("auth_state_without_authProfile_and_allowed_domains_returns_exit_2_policy_error", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := writePolicyTestSpec(t, tmpDir, "auth_conflict.assay.json", spec.TestSpec{
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_auth_conflict",
			Title:     "Auth state conflict",
			Driver:    "web",
			Metadata:  &spec.Metadata{ReadOnlySafe: true},
			Steps: []spec.Step{
				{ID: "s1", Order: 1, Intent: "Open status", DriverTarget: "web", Action: "open", Input: &spec.StepInput{URL: "https://app.example.com/status"}},
			},
		})

		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				drv := driver.NewBrowserDriver(driver.WithCommandRunner(func(context.Context, string, []string, []string) (driver.CommandOutput, error) {
					t.Fatal("driver must not be invoked on SRS-005 conflict")
					return driver.CommandOutput{}, nil
				}))
				ver := verifier.NewHardVerifier(drv, verifier.HardOptions{PollTimeout: 20 * time.Millisecond})
				return runner.NewDeterministicRunner(drv, ver, runner.Options{
					SessionID:      cfg.SessionID,
					SpecFile:       cfg.SpecFile,
					Env:            cfg.Env,
					AllowedDomains: cfg.AllowedDomains,
					AuthStatePath:  cfg.AuthStatePath,
					AuthMode:       cfg.AuthMode,
					RetryBackoff:   time.Millisecond,
				}), nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--allowed-domains", "app.example.com",
			"--auth-state", ".assay/state.json",
			"--json",
			specPath,
		}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected ExitConfigOrInfra (%d), got %d (out=%s err=%s)", ExitConfigOrInfra, code, out.String(), errBuf.String())
		}
		if !strings.Contains(out.String(), driver.ErrCodeDriverPolicy) || !strings.Contains(out.String(), "authProfile") {
			t.Fatalf("expected ASY-DRV-POLICY guidance mentioning authProfile, got %s", out.String())
		}
	})
}
