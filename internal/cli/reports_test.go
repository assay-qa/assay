package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
	"github.com/assay-qa/assay/internal/verifier"
)

func TestInitCommand(t *testing.T) {
	t.Run("default_web_github_scaffolds_valid_config_spec_and_workflow", func(t *testing.T) {
		dir := t.TempDir()
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"init", "--dir", dir, "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
		}

		var rep InitReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode InitReport: %v", err)
		}
		if rep.Driver != "web" || rep.CI != "github" || len(rep.CreatedFiles) != 3 {
			t.Fatalf("unexpected InitReport: %+v", rep)
		}

		cfgPath := filepath.Join(dir, "assay.config.json")
		cfg, err := model.LoadConfig(cfgPath)
		if err != nil {
			t.Fatalf("LoadConfig scaffolded assay.config.json: %v", err)
		}
		if _, err := model.BuildRouterFromConfig(cfg); err != nil {
			t.Fatalf("BuildRouterFromConfig scaffolded assay.config.json: %v", err)
		}

		specPath := filepath.Join(dir, "tests", "smoke.assay.json")
		sp, err := spec.LoadFile(specPath)
		if err != nil {
			t.Fatalf("LoadFile smoke spec: %v", err)
		}
		if verrs := spec.Validate(sp); len(verrs) > 0 {
			t.Fatalf("Validate smoke spec failed: %v", verrs)
		}

		wfRaw, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "assay.yml"))
		if err != nil {
			t.Fatalf("read workflow: %v", err)
		}
		wf := string(wfRaw)
		if !strings.Contains(wf, "uses: assay-qa/action@v1") || !strings.Contains(wf, "triage-on-fail") || !strings.Contains(wf, "post-pr-comment") {
			t.Fatalf("workflow missing expected assay-qa/action@v1 inputs:\n%s", wf)
		}

		// Idempotent second run without --force skips existing files.
		out.Reset()
		errBuf.Reset()
		code = ExecuteWithDeps([]string{"init", "--dir", dir, "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0 on second init, got %d", code)
		}
		var rep2 InitReport
		_ = json.Unmarshal(out.Bytes(), &rep2)
		if len(rep2.CreatedFiles) != 0 || len(rep2.SkippedFiles) != 3 {
			t.Fatalf("expected 3 skipped files on repeat init, got %+v", rep2)
		}

		// --force overwrites existing files.
		out.Reset()
		code = ExecuteWithDeps([]string{"init", "--dir", dir, "--force", "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0 with --force, got %d", code)
		}
		var rep3 InitReport
		_ = json.Unmarshal(out.Bytes(), &rep3)
		if len(rep3.CreatedFiles) != 3 {
			t.Fatalf("expected 3 recreated files with --force, got %+v", rep3)
		}
	})

	for _, tc := range []struct {
		flagDriver string
		wantDriver string
	}{
		{flagDriver: "desktop", wantDriver: "desktop"},
		{flagDriver: "hybrid", wantDriver: "hybrid-electron"},
	} {
		t.Run("driver_"+tc.flagDriver+"_ci_none", func(t *testing.T) {
			dir := t.TempDir()
			var out, errBuf bytes.Buffer
			code := ExecuteWithDeps([]string{"init", "--dir", dir, "--driver", tc.flagDriver, "--ci", "none", "--json"}, &out, &errBuf, Dependencies{})
			if code != ExitOK {
				t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
			}
			sp, err := spec.LoadFile(filepath.Join(dir, "tests", "smoke.assay.json"))
			if err != nil {
				t.Fatalf("LoadFile starter spec: %v", err)
			}
			if sp.Driver != tc.wantDriver {
				t.Fatalf("expected driver %q, got %q", tc.wantDriver, sp.Driver)
			}
			if verrs := spec.Validate(sp); len(verrs) > 0 {
				t.Fatalf("Validate starter spec failed: %v", verrs)
			}
			if _, err := os.Stat(filepath.Join(dir, ".github", "workflows", "assay.yml")); !os.IsNotExist(err) {
				t.Fatalf("expected no workflow with --ci none")
			}
		})
	}

	t.Run("ci_gitlab_generates_valid_pipeline", func(t *testing.T) {
		dir := t.TempDir()
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"init", "--dir", dir, "--ci", "gitlab", "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0 for --ci gitlab, got %d (stderr=%s)", code, errBuf.String())
		}
		raw, err := os.ReadFile(filepath.Join(dir, ".gitlab-ci.yml"))
		if err != nil {
			t.Fatalf("read .gitlab-ci.yml: %v", err)
		}
		gl := string(raw)
		if !strings.Contains(gl, "ghcr.io/assay-qa/assay-runner") || !strings.Contains(gl, "--junit reports/junit.xml") || !strings.Contains(gl, "--allow-quarantined-pass") {
			t.Fatalf("unexpected .gitlab-ci.yml content:\n%s", gl)
		}
	})

	t.Run("ci_jenkins_generates_valid_pipeline", func(t *testing.T) {
		dir := t.TempDir()
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"init", "--dir", dir, "--ci", "jenkins", "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0 for --ci jenkins, got %d (stderr=%s)", code, errBuf.String())
		}
		var rep InitReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode InitReport: %v", err)
		}
		if rep.CI != "jenkins" || len(rep.CreatedFiles) != 3 {
			t.Fatalf("unexpected InitReport: %+v", rep)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "Jenkinsfile"))
		if err != nil {
			t.Fatalf("read Jenkinsfile: %v", err)
		}
		jf := string(raw)
		for _, want := range []string{"pipeline {", "ghcr.io/assay-qa/assay-runner:latest", "assay validate", "--history-db .assay/history.db", "status == 3", "junit allowEmptyResults: true"} {
			if !strings.Contains(jf, want) {
				t.Fatalf("Jenkinsfile missing %q:\n%s", want, jf)
			}
		}
		// Repeat without --force skips Jenkinsfile cleanly.
		out.Reset()
		code = ExecuteWithDeps([]string{"init", "--dir", dir, "--ci", "jenkins", "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0 on repeat jenkins init, got %d", code)
		}
		var rep2 InitReport
		_ = json.Unmarshal(out.Bytes(), &rep2)
		if len(rep2.CreatedFiles) != 0 || len(rep2.SkippedFiles) != 3 {
			t.Fatalf("expected 3 skipped files on repeat init, got %+v", rep2)
		}
	})

	t.Run("ci_bitbucket_generates_valid_pipeline", func(t *testing.T) {
		dir := t.TempDir()
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"init", "--dir", dir, "--ci", "bitbucket", "--json"}, &out, &errBuf, Dependencies{})
		if code != ExitOK {
			t.Fatalf("expected exit 0 for --ci bitbucket, got %d (stderr=%s)", code, errBuf.String())
		}
		var rep InitReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode InitReport: %v", err)
		}
		if rep.CI != "bitbucket" || len(rep.CreatedFiles) != 3 {
			t.Fatalf("unexpected InitReport: %+v", rep)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "bitbucket-pipelines.yml"))
		if err != nil {
			t.Fatalf("read bitbucket-pipelines.yml: %v", err)
		}
		bb := string(raw)
		for _, want := range []string{"pipelines:", "pull-requests:", "ghcr.io/assay-qa/assay-runner:latest", "--history-db .assay/history.db", "\"$code\" -eq 3", "artifacts:"} {
			if !strings.Contains(bb, want) {
				t.Fatalf("bitbucket-pipelines.yml missing %q:\n%s", want, bb)
			}
		}
	})

	t.Run("invalid_driver_or_ci_returns_exit_2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := ExecuteWithDeps([]string{"init", "--dir", t.TempDir(), "--driver", "mobile"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d, got %d", ExitConfigOrInfra, code)
		}
		errBuf.Reset()
		if code := ExecuteWithDeps([]string{"init", "--dir", t.TempDir(), "--ci", "unknown-ci"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d, got %d", ExitConfigOrInfra, code)
		}
	})
}

func writeValidSpecFixture(t *testing.T, dir, fileName, testID string, acRefs []string) string {
	t.Helper()
	path := filepath.Join(dir, fileName)
	sp := spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        testID,
		Title:     "Fixture " + testID,
		Driver:    "web",
		Metadata: &spec.Metadata{
			ACRefs: acRefs,
		},
		Steps: []spec.Step{
			{
				ID:           "step_1",
				Order:        1,
				Intent:       "Verify main page loads",
				DriverTarget: "web",
				Action:       "open",
				Input:        &spec.StepInput{URL: "http://127.0.0.1/"},
				Assertions: []spec.Assertion{
					{
						ID:         "a1_text",
						Mode:       "hard",
						Kind:       "text_equals",
						Expected:   "$19.20",
						ACClauseID: firstAC(acRefs),
					},
				},
			},
		},
	}
	raw, err := json.MarshalIndent(sp, "", "  ")
	if err != nil {
		t.Fatalf("marshal spec %s: %v", testID, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatalf("write spec %s: %v", path, err)
	}
	return path
}

func firstAC(acRefs []string) string {
	if len(acRefs) == 0 {
		return ""
	}
	return acRefs[0]
}

func TestRunParallelExecution(t *testing.T) {
	t.Run("parallel_4_runs_concurrently_with_isolated_sessions", func(t *testing.T) {
		tmpDir := t.TempDir()
		paths := make([]string, 0, 6)
		for i := 0; i < 6; i++ {
			p := writeValidSpecFixture(t, tmpDir, fmt.Sprintf("spec_%d.assay.json", i+1), fmt.Sprintf("tst_par_%d", i+1), nil)
			paths = append(paths, p)
		}

		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		var mu sync.Mutex
		sessions := make(map[string]bool)

		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				mu.Lock()
				sessions[cfg.SessionID] = true
				mu.Unlock()
				return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(25 * time.Millisecond)
					inFlight.Add(-1)
					return runner.RunResult{
						RunID:       "run_par_" + sp.ID,
						TestID:      sp.ID,
						FinalState:  runner.StatePassRecord,
						Passed:      true,
						StepsPassed: 1,
						StepsTotal:  1,
					}, nil
				}), nil
			},
		}

		args := append([]string{"run", "--parallel", "4", "--session", "ci", "--json"}, paths...)
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps(args, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v", err)
		}
		if !rep.AllPassed || rep.PassedSpecs != 6 || len(rep.Results) != 6 {
			t.Fatalf("unexpected RunReport: %+v", rep)
		}
		if maxInFlight.Load() < 2 || maxInFlight.Load() > 4 {
			t.Fatalf("expected concurrent in-flight workers in [2,4], got %d", maxInFlight.Load())
		}
		if len(sessions) != 6 {
			t.Fatalf("expected 6 distinct isolated session IDs, got %d (%v)", len(sessions), sessions)
		}
		for i, res := range rep.Results {
			wantID := fmt.Sprintf("tst_par_%d", i+1)
			if res.TestID != wantID {
				t.Fatalf("expected deterministic result order index %d=%q, got %q", i, wantID, res.TestID)
			}
		}
	})

	t.Run("parallel_above_safe_cap_emits_unv02_warning_and_zero_exits_2", func(t *testing.T) {
		tmpDir := t.TempDir()
		p := writeValidSpecFixture(t, tmpDir, "single.assay.json", "tst_warn_01", nil)

		var out, errBuf bytes.Buffer
		if code := ExecuteWithDeps([]string{"run", "--parallel", "0", p}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d for --parallel 0, got %d", ExitConfigOrInfra, code)
		}

		out.Reset()
		errBuf.Reset()
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{FinalState: runner.StatePassRecord, Passed: true}}, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", "--parallel", "6", "--json", p}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d", code)
		}
		if !strings.Contains(errBuf.String(), "UNV-02") {
			t.Fatalf("expected UNV-02 warning in stderr, got %q", errBuf.String())
		}
		var rep RunReport
		_ = json.Unmarshal(out.Bytes(), &rep)
		if len(rep.Warnings) == 0 || !strings.Contains(rep.Warnings[0], "UNV-02") {
			t.Fatalf("expected UNV-02 warning in RunReport.Warnings, got %+v", rep.Warnings)
		}
	})
}

func TestRunJUnitAndSARIFEmitters(t *testing.T) {
	tmpDir := t.TempDir()
	passSpec := writeValidSpecFixture(t, tmpDir, "pass.assay.json", "tst_pass_01", []string{"PAY-10#AC-1"})
	failSpec := writeValidSpecFixture(t, tmpDir, "fail.assay.json", "tst_fail_02", []string{"PAY-42#AC-3"})

	junitPath := filepath.Join(tmpDir, "reports", "junit.xml")
	sarifPath := filepath.Join(tmpDir, "reports", "assay.sarif")

	deps := Dependencies{
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			if strings.HasSuffix(cfg.SpecFile, "pass.assay.json") {
				return &stubRunner{
					res: runner.RunResult{
						RunID:       "run_rep_1",
						TestID:      "tst_pass_01",
						FinalState:  runner.StatePassRecord,
						Passed:      true,
						StepsPassed: 1,
						StepsTotal:  1,
						DurationMS:  120,
					},
				}, nil
			}
			return &stubRunner{
				res: runner.RunResult{
					RunID:                "run_rep_2",
					TestID:               "tst_fail_02",
					FinalState:           runner.StateFailRecord,
					Passed:               false,
					ErrorCode:            "ASY-ASSERT-FAIL",
					Error:                "cart total mismatch",
					EvidenceManifestPath: filepath.Join(tmpDir, "ev", "run_rep_2", "tst_fail_02", "evidence.manifest.json"),
					StepsTotal:           1,
					DurationMS:           240,
					Steps: []runner.StepResult{
						{
							StepID: "step_1",
							Order:  1,
							Intent: "Verify main page loads",
							Action: "open",
							Passed: false,
							Assertions: []verifier.AssertionResult{
								{
									AssertionID: "a1_text",
									Kind:        "text_equals",
									Mode:        "hard",
									Verdict:     verifier.VerdictFail,
									Expected:    "$19.20",
									Actual:      "$24.00",
									Error:       "text mismatch",
								},
							},
						},
					},
				},
			}, nil
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"run", "--triage", "--junit", junitPath, "--sarif", sarifPath, "--json", passSpec, failSpec}, &out, &errBuf, deps)
	if code != ExitTestFail {
		t.Fatalf("expected exit %d, got %d (stderr=%s)", ExitTestFail, code, errBuf.String())
	}

	xmlBytes, err := os.ReadFile(junitPath)
	if err != nil {
		t.Fatalf("read junit report: %v", err)
	}
	var suites junitTestSuites
	if err := xml.Unmarshal(xmlBytes, &suites); err != nil {
		t.Fatalf("unmarshal JUnit XML: %v\nraw=%s", err, string(xmlBytes))
	}
	if suites.Tests != 2 || suites.Failures != 1 || len(suites.TestSuites) != 1 || len(suites.TestSuites[0].TestCases) != 2 {
		t.Fatalf("unexpected JUnit structure: %+v", suites)
	}
	failCase := suites.TestSuites[0].TestCases[1]
	if failCase.Failure == nil || !strings.Contains(failCase.Failure.Body, "acClauseId=PAY-42#AC-3") || !strings.Contains(failCase.Failure.Body, "assertion=a1_text") {
		t.Fatalf("expected JUnit failure details linking assertion & AC clause, got %+v", failCase.Failure)
	}

	sarifBytes, err := os.ReadFile(sarifPath)
	if err != nil {
		t.Fatalf("read sarif report: %v", err)
	}
	var sarif sarifLog
	if err := json.Unmarshal(sarifBytes, &sarif); err != nil {
		t.Fatalf("unmarshal SARIF JSON: %v", err)
	}
	if sarif.Version != "2.1.0" || len(sarif.Runs) != 1 || sarif.Runs[0].Tool.Driver.Name != "Assay" {
		t.Fatalf("unexpected SARIF metadata: %+v", sarif)
	}
	if len(sarif.Runs[0].Results) != 1 || sarif.Runs[0].Results[0].RuleID != "ASY-ASSERT-FAIL" {
		t.Fatalf("unexpected SARIF results: %+v", sarif.Runs[0].Results)
	}
	res0 := sarif.Runs[0].Results[0]
	if res0.Level != "error" || res0.Properties["acClauseId"] != "PAY-42#AC-3" || !strings.Contains(res0.Message.Text, "PAY-42#AC-3") {
		t.Fatalf("expected SARIF result linked to PAY-42#AC-3, got %+v", res0)
	}
}

func TestRunQuarantineExitCode3(t *testing.T) {
	seedQuarantinedStore := func(t *testing.T, path, testID string) {
		t.Helper()
		st := triage.NewFileFlakeStore(path, triage.DefaultFlakeWindow)
		for i := 0; i < triage.ConsecutiveFlakyPassLimit; i++ {
			if _, err := st.RecordRun(triage.RunObservation{
				RunID:       fmt.Sprintf("seed_%d", i),
				TestID:      testID,
				Passed:      true,
				FlakyPass:   true,
				RetriesUsed: 1,
			}); err != nil {
				t.Fatalf("seed flake store: %v", err)
			}
		}
		ok, err := st.IsQuarantined(testID)
		if err != nil || !ok {
			t.Fatalf("expected %s to be seeded as QUARANTINED (ok=%v err=%v)", testID, ok, err)
		}
	}

	t.Run("only_quarantined_fails_with_flag_returns_exit_3_and_sarif_warning", func(t *testing.T) {
		tmpDir := t.TempDir()
		flakySpec := writeValidSpecFixture(t, tmpDir, "flaky.assay.json", "tst_flaky_01", []string{"PAY-9#AC-1"})
		healthySpec := writeValidSpecFixture(t, tmpDir, "healthy.assay.json", "tst_healthy_01", nil)
		flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")
		sarifPath := filepath.Join(tmpDir, "reports", "assay.sarif")
		seedQuarantinedStore(t, flakePath, "tst_flaky_01")

		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				if strings.HasSuffix(cfg.SpecFile, "healthy.assay.json") {
					return &stubRunner{res: runner.RunResult{RunID: "r_h", TestID: "tst_healthy_01", FinalState: runner.StatePassRecord, Passed: true}}, nil
				}
				return &stubRunner{res: runner.RunResult{RunID: "r_f", TestID: "tst_flaky_01", FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-DRV-TIMEOUT", Error: "transient timeout"}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--flake-store", flakePath, "--allow-quarantined-pass", "--sarif", sarifPath, "--json", flakySpec, healthySpec}, &out, &errBuf, deps)
		if code != ExitQuarantinedOnly {
			t.Fatalf("expected exit %d (ExitQuarantinedOnly), got %d (stderr=%s out=%s)", ExitQuarantinedOnly, code, errBuf.String(), out.String())
		}

		var rep RunReport
		_ = json.Unmarshal(out.Bytes(), &rep)
		if rep.QuarantinedFailedSpecs != 1 || rep.FailedSpecs != 1 {
			t.Fatalf("unexpected RunReport quarantine counts: %+v", rep)
		}

		sarifBytes, _ := os.ReadFile(sarifPath)
		var sarif sarifLog
		_ = json.Unmarshal(sarifBytes, &sarif)
		if len(sarif.Runs[0].Results) != 1 || sarif.Runs[0].Results[0].Level != "warning" {
			t.Fatalf("expected quarantined failure to emit SARIF warning level, got %+v", sarif.Runs[0].Results)
		}
	})

	t.Run("active_failure_alongside_quarantined_returns_exit_1", func(t *testing.T) {
		tmpDir := t.TempDir()
		flakySpec := writeValidSpecFixture(t, tmpDir, "flaky.assay.json", "tst_flaky_01", nil)
		activeSpec := writeValidSpecFixture(t, tmpDir, "active.assay.json", "tst_active_02", nil)
		flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")
		seedQuarantinedStore(t, flakePath, "tst_flaky_01")

		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				if strings.HasSuffix(cfg.SpecFile, "flaky.assay.json") {
					return &stubRunner{res: runner.RunResult{RunID: "r_f", TestID: "tst_flaky_01", FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-DRV-TIMEOUT"}}, nil
				}
				return &stubRunner{res: runner.RunResult{RunID: "r_a", TestID: "tst_active_02", FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-ASSERT-FAIL"}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--flake-store", flakePath, "--allow-quarantined-pass", flakySpec, activeSpec}, &out, &errBuf, deps)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d when active test fails, got %d", ExitTestFail, code)
		}
	})

	t.Run("quarantined_failure_without_flag_returns_exit_1", func(t *testing.T) {
		tmpDir := t.TempDir()
		flakySpec := writeValidSpecFixture(t, tmpDir, "flaky.assay.json", "tst_flaky_01", nil)
		flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")
		seedQuarantinedStore(t, flakePath, "tst_flaky_01")

		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{RunID: "r_f", TestID: "tst_flaky_01", FinalState: runner.StateFailRecord, Passed: false}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--flake-store", flakePath, flakySpec}, &out, &errBuf, deps)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d without --allow-quarantined-pass, got %d", ExitTestFail, code)
		}
	})

	t.Run("all_pass_with_flag_returns_exit_0", func(t *testing.T) {
		tmpDir := t.TempDir()
		okSpec := writeValidSpecFixture(t, tmpDir, "ok.assay.json", "tst_ok_01", nil)
		flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")

		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{RunID: "r_ok", TestID: "tst_ok_01", FinalState: runner.StatePassRecord, Passed: true}}, nil
			},
		}
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--flake-store", flakePath, "--allow-quarantined-pass", okSpec}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d", code)
		}
	})
}

func TestExpandDoubleStarGlob(t *testing.T) {
	tmpDir := t.TempDir()
	a := writeValidSpecFixture(t, tmpDir, filepath.Join("tests", "a.assay.json"), "t_a", nil)
	b := writeValidSpecFixture(t, tmpDir, filepath.Join("tests", "nested", "deep", "b.assay.json"), "t_b", nil)
	_ = os.WriteFile(filepath.Join(tmpDir, "tests", "ignore.txt"), []byte("nope"), 0o600)

	pat := filepath.ToSlash(filepath.Join(tmpDir, "tests", "**", "*.assay.json"))
	got, err := expandSpecPaths([]string{pat})
	if err != nil {
		t.Fatalf("expandSpecPaths: %v", err)
	}
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("expected [%s %s], got %v", a, b, got)
	}
}
