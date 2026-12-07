package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRunStepFlagForwarding(t *testing.T) {
	tmpDir := t.TempDir()
	specPath := writeValidSpecFixture(t, tmpDir, "step.assay.json", "tst_step_01", []string{"CHK-1#AC-1"})

	var seenStopAtStep string
	deps := Dependencies{
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			seenStopAtStep = cfg.StopAtStep
			return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
				return runner.RunResult{
					RunID:      "r_step",
					TestID:     sp.ID,
					FinalState: runner.StatePassRecord,
					Passed:     true,
				}, nil
			}), nil
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"run", "--step", "step_2", "--json", specPath}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
	}
	if seenStopAtStep != "step_2" {
		t.Fatalf("expected RunConfig.StopAtStep == %q, got %q", "step_2", seenStopAtStep)
	}
}

func TestRunRetriesFlakyPassQuarantineAndAbortedNoRetry(t *testing.T) {
	t.Run("flaky_pass_and_quarantine", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := writeValidSpecFixture(t, tmpDir, "retry.assay.json", "tst_retry_01", []string{"CHK-1#AC-1"})
		flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")

		runFlakyOnce := func(t *testing.T) RunReport {
			t.Helper()
			var calls atomic.Int32
			var sessionIDs []string
			deps := Dependencies{
				RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
					sessionIDs = append(sessionIDs, cfg.SessionID)
					return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
						n := calls.Add(1)
						if n == 1 {
							return runner.RunResult{
								RunID:      "r_attempt_1",
								TestID:     sp.ID,
								FinalState: runner.StateFailRecord,
								Passed:     false,
								ErrorCode:  "ASY-DRV-TIMEOUT",
								Error:      "transient timeout",
								LLMCalls:   1,
								LLMCostUSD: 0.01,
								DurationMS: 50,
							}, nil
						}
						return runner.RunResult{
							RunID:      "r_attempt_2",
							TestID:     sp.ID,
							FinalState: runner.StatePassRecord,
							Passed:     true,
							LLMCalls:   0,
							LLMCostUSD: 0,
							DurationMS: 40,
						}, nil
					}), nil
				},
			}

			var out, errBuf bytes.Buffer
			code := ExecuteWithDeps([]string{
				"run",
				"--retries", "2",
				"--flake-store", flakePath,
				"--json",
				specPath,
			}, &out, &errBuf, deps)
			if code != ExitOK {
				t.Fatalf("expected exit 0 on recovered retry, got %d (stderr=%s)", code, errBuf.String())
			}
			if len(sessionIDs) != 2 || !strings.HasSuffix(sessionIDs[1], "_retry1") {
				t.Fatalf("expected 2 isolated attempt sessions ending in _retry1, got %v", sessionIDs)
			}

			var rep RunReport
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatalf("unmarshal RunReport: %v", err)
			}
			return rep
		}

		rep := runFlakyOnce(t)
		if !rep.AllPassed || rep.PassedSpecs != 1 || rep.FlakyPassedSpecs != 1 {
			t.Fatalf("expected AllPassed=true PassedSpecs=1 FlakyPassedSpecs=1, got %+v", rep)
		}
		if len(rep.Results) != 1 || !rep.Results[0].Passed || !rep.Results[0].FlakyPass || rep.Results[0].TestRetriesUsed != 1 {
			t.Fatalf("expected FlakyPass=true TestRetriesUsed=1, got %+v", rep.Results)
		}
		if rep.Results[0].LLMCalls != 1 || rep.Results[0].LLMCostUSD != 0.01 || rep.Results[0].DurationMS != 90 {
			t.Fatalf("expected aggregated attempt metrics (1 call, $0.01, 90ms), got %+v", rep.Results[0])
		}
		if len(rep.Warnings) == 0 || !strings.Contains(strings.Join(rep.Warnings, "\n"), "FLAKY_PASS") {
			t.Fatalf("expected FLAKY_PASS warning, got %v", rep.Warnings)
		}

		// Trigger consecutive flaky passes to verify quarantine promotion in FileFlakeStore.
		for i := 1; i < triage.ConsecutiveFlakyPassLimit; i++ {
			_ = runFlakyOnce(t)
		}
		st := triage.NewFileFlakeStore(flakePath, triage.DefaultFlakeWindow)
		quarantined, err := st.IsQuarantined("tst_retry_01")
		if err != nil || !quarantined {
			t.Fatalf("expected tst_retry_01 quarantined after %d flaky passes (quarantined=%v err=%v)", triage.ConsecutiveFlakyPassLimit, quarantined, err)
		}
	})

	t.Run("aborted_does_not_retry", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := writeValidSpecFixture(t, tmpDir, "abort.assay.json", "tst_abort_01", []string{"CHK-1#AC-1"})

		var attempts atomic.Int32
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				attempts.Add(1)
				return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
					return runner.RunResult{
						RunID:      "r_abort",
						TestID:     sp.ID,
						FinalState: runner.StateAborted,
						Passed:     false,
						ErrorCode:  "ASY-SCHEMA-001",
						Error:      "unknown stop step",
					}, nil
				}), nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--retries", "2", "--json", specPath}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d for aborted run, got %d (stderr=%s)", ExitConfigOrInfra, code, errBuf.String())
		}
		if attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt without retry on StateAborted, got %d", attempts.Load())
		}
	})
}

func TestDeepDoctorCommand(t *testing.T) {
	mockLookPath := func(file string) (string, error) {
		switch file {
		case "agent-browser":
			return "/usr/local/bin/agent-browser", nil
		case "agent-desktop":
			return "/usr/local/bin/agent-desktop", nil
		case "ffmpeg":
			return "/usr/local/bin/ffmpeg", nil
		default:
			return "", os.ErrNotExist
		}
	}

	healthyRunner := func(_ context.Context, binary string, args []string, _ []string) (driver.CommandOutput, error) {
		switch {
		case strings.HasSuffix(binary, "agent-browser") && len(args) >= 2 && args[0] == "doctor":
			return driver.CommandOutput{Stdout: `{"success":true,"data":{"ready":true,"version":"0.4.2","summary":"chromium ok"}}`}, nil
		case strings.HasSuffix(binary, "agent-desktop") && len(args) >= 2 && args[0] == "status":
			return driver.CommandOutput{Stdout: `{"ok":true,"data":{"ready":true,"version":"0.2.1","status":"accessibility granted"}}`}, nil
		case strings.HasSuffix(binary, "ffmpeg") && len(args) >= 1 && args[0] == "-version":
			return driver.CommandOutput{Stdout: "ffmpeg version 7.0.1 Copyright (c) 2000-2024\nbuilt with Apple clang"}, nil
		default:
			return driver.CommandOutput{ExitCode: 1}, nil
		}
	}

	writeConfig := func(t *testing.T, dir, raw string) string {
		t.Helper()
		p := filepath.Join(dir, "assay.config.json")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return p
	}

	validConfigJSON := `{
		"schemaVersion": "assay.config.v1",
		"providers": {
			"local": {"type": "ollama", "model": "qwen2.5:7b", "baseUrl": "http://127.0.0.1:11434"},
			"cloud": {"type": "gemini", "model": "gemini-2.5-flash", "apiKeyEnv": "TEST_DOCTOR_GEMINI_KEY"}
		},
		"roles": {
			"ROLE-02": {"primary": "local", "fallbacks": ["cloud"]}
		}
	}`

	t.Run("ready_with_drivers_and_model_spi", func(t *testing.T) {
		const canarySecret = "sk-secret-do-not-print"
		t.Setenv("TEST_DOCTOR_GEMINI_KEY", canarySecret)

		tmpDir := t.TempDir()
		cfgPath := writeConfig(t, tmpDir, validConfigJSON)
		httpClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/tags" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"models":[]}`)),
						Header:     make(http.Header),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			}),
		}

		deps := Dependencies{
			LookPath:         mockLookPath,
			DoctorRunner:     healthyRunner,
			DoctorHTTPClient: httpClient,
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"doctor", "--config", cfgPath, "--json"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
		}
		if strings.Contains(out.String(), canarySecret) || strings.Contains(errBuf.String(), canarySecret) {
			t.Fatalf("doctor JSON output leaked raw API key value")
		}

		var rep DoctorReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode DoctorReport: %v", err)
		}
		if !rep.Ready || rep.ModelSPI == nil || !rep.ModelSPI.Valid || len(rep.ModelSPI.Providers) != 2 {
			t.Fatalf("unexpected DoctorReport: %+v", rep)
		}
		for _, c := range rep.Checks {
			if c.Version == "" || c.Healthy == nil || !*c.Healthy {
				t.Fatalf("expected populated Version and Healthy=true for check %+v", c)
			}
		}
		for _, p := range rep.ModelSPI.Providers {
			if !p.Ready {
				t.Fatalf("expected provider %+v to be ready", p)
			}
		}

		// Also verify text output never leaks raw secret.
		out.Reset()
		errBuf.Reset()
		code = ExecuteWithDeps([]string{"doctor", "--config", cfgPath}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 for text doctor, got %d", code)
		}
		if strings.Contains(out.String(), canarySecret) || strings.Contains(errBuf.String(), canarySecret) {
			t.Fatalf("doctor text output leaked raw API key value")
		}
	})

	t.Run("unhealthy_agent_browser_returns_exit_2", func(t *testing.T) {
		deps := Dependencies{
			LookPath: mockLookPath,
			DoctorRunner: func(ctx context.Context, binary string, args []string, env []string) (driver.CommandOutput, error) {
				if strings.HasSuffix(binary, "agent-browser") {
					return driver.CommandOutput{
						ExitCode: 1,
						Stdout:   `{"ready":false,"summary":"daemon crashed"}`,
					}, nil
				}
				return healthyRunner(ctx, binary, args, env)
			},
		}
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"doctor", "--json"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d, got %d", ExitConfigOrInfra, code)
		}
		var rep DoctorReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode DoctorReport: %v", err)
		}
		if rep.Ready {
			t.Fatalf("expected Ready=false when agent-browser is unhealthy, got %+v", rep)
		}
	})

	t.Run("invalid_config_or_all_providers_unready_returns_exit_2", func(t *testing.T) {
		tmpDir := t.TempDir()
		badCfgPath := writeConfig(t, tmpDir, `{not valid json`)
		deps := Dependencies{
			LookPath:     mockLookPath,
			DoctorRunner: healthyRunner,
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"doctor", "--config", badCfgPath, "--json"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d on invalid config, got %d", ExitConfigOrInfra, code)
		}
		var rep DoctorReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode DoctorReport: %v", err)
		}
		if rep.Ready || rep.ModelSPI == nil || rep.ModelSPI.Valid {
			t.Fatalf("expected Ready=false & ModelSPI.Valid=false, got %+v", rep)
		}

		// Valid config syntax, but both Ollama (HTTP 503) and Gemini (unset env) are unready.
		t.Setenv("TEST_DOCTOR_GEMINI_KEY", "")
		unreadyCfgPath := filepath.Join(tmpDir, "unready.config.json")
		if err := os.WriteFile(unreadyCfgPath, []byte(validConfigJSON), 0o600); err != nil {
			t.Fatalf("write unready config: %v", err)
		}
		deps.DoctorHTTPClient = &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader("down")),
					Header:     make(http.Header),
				}, nil
			}),
		}

		out.Reset()
		errBuf.Reset()
		code = ExecuteWithDeps([]string{"doctor", "--config", unreadyCfgPath, "--json"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d when all providers unready, got %d", ExitConfigOrInfra, code)
		}
		var rep2 DoctorReport
		if err := json.Unmarshal(out.Bytes(), &rep2); err != nil {
			t.Fatalf("decode DoctorReport: %v", err)
		}
		if rep2.Ready || rep2.ModelSPI == nil || !rep2.ModelSPI.Valid {
			t.Fatalf("expected Ready=false & ModelSPI.Valid=true, got %+v", rep2)
		}
	})

	t.Run("bedrock_provider_readiness_with_sigv4_or_bearer", func(t *testing.T) {
		tmpDir := t.TempDir()
		bedrockCfg := `{
			"schemaVersion": "assay.config.v1",
			"providers": {
				"aws": {"type": "bedrock", "model": "us.anthropic.claude-sonnet-4-20250514-v1:0", "region": "us-east-1"}
			},
			"roles": {
				"ROLE-05": {"primary": "aws"}
			}
		}`
		cfgPath := writeConfig(t, tmpDir, bedrockCfg)
		deps := Dependencies{LookPath: mockLookPath, DoctorRunner: healthyRunner}

		// Missing credentials -> Ready=false (exit 2).
		t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"doctor", "--config", cfgPath, "--json"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d without Bedrock credentials, got %d", ExitConfigOrInfra, code)
		}

		// SigV4 credentials set -> Ready=true (exit 0) without leaking secret.
		const secretCanary = "wJalrXUtnFEMI-bedrock-secret-canary"
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
		t.Setenv("AWS_SECRET_ACCESS_KEY", secretCanary)
		out.Reset()
		errBuf.Reset()
		code = ExecuteWithDeps([]string{"doctor", "--config", cfgPath, "--json"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 with SigV4 credentials, got %d (out=%s err=%s)", code, out.String(), errBuf.String())
		}
		if strings.Contains(out.String(), secretCanary) {
			t.Fatalf("doctor output leaked AWS_SECRET_ACCESS_KEY")
		}
	})
}
