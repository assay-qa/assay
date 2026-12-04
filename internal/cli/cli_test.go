package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

func TestVersionJSON(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"version", "--json"}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"version"`) {
		t.Fatalf("expected version JSON output, got %q", out.String())
	}
}

func TestDoctorMissingAndPresent(t *testing.T) {
	t.Run("ready_when_agent_browser_present", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			LookPath: func(file string) (string, error) {
				if file == "agent-browser" {
					return "/usr/local/bin/agent-browser", nil
				}
				return "", errors.New("not found")
			},
		}
		code := ExecuteWithDeps([]string{"doctor", "--json"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 when required driver present, got %d", code)
		}
		var rep DoctorReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("invalid doctor JSON: %v", err)
		}
		if !rep.Ready {
			t.Fatalf("expected Ready=true, got %+v", rep)
		}
	})

	t.Run("not_ready_when_required_missing", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			LookPath: func(file string) (string, error) {
				return "", errors.New("not found")
			},
		}
		code := ExecuteWithDeps([]string{"doctor", "--json"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d when agent-browser missing, got %d", ExitConfigOrInfra, code)
		}
	})
}

func TestValidateValidAndInvalid(t *testing.T) {
	validPath := filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json")
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"validate", validPath}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected valid spec exit 0, got %d (stderr=%s)", code, errBuf.String())
	}

	tmpDir := t.TempDir()
	badFile := filepath.Join(tmpDir, "bad.assay.json")
	if err := os.WriteFile(badFile, []byte(`{"schemaVersion":"assay.test.v1","id":"x","title":"t","driver":"web","steps":[]}`), 0o600); err != nil {
		t.Fatalf("write temp bad spec: %v", err)
	}

	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{"validate", "--json", badFile}, &out, &errBuf, Dependencies{})
	if code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for invalid spec, got %d", ExitConfigOrInfra, code)
	}
	if !strings.Contains(out.String(), `"ASY-SCHEMA-001"`) {
		t.Fatalf("expected ASY-SCHEMA-001 in validate output, got %q", out.String())
	}
}

func TestUnknownAndPlannedCommands(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteWithDeps([]string{"coverage", "unexpected-positional"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for invalid coverage args, got %d", ExitConfigOrInfra, code)
	}
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"bogus"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for unknown command, got %d", ExitConfigOrInfra, code)
	}
}

func TestStudioCommandValidation(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteWithDeps([]string{"studio", "--port", "70000"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for invalid studio port, got %d", ExitConfigOrInfra, code)
	}
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"studio", "extra-arg"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for unexpected positional arg, got %d", ExitConfigOrInfra, code)
	}
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"studio", "--config", filepath.Join(t.TempDir(), "missing.json")}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for missing --config, got %d", ExitConfigOrInfra, code)
	}
}

type stubRunner struct {
	res runner.RunResult
	err error
}

func (s *stubRunner) Execute(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
	out := s.res
	if out.TestID == "" && sp != nil {
		out.TestID = sp.ID
	}
	return out, s.err
}

func TestRunCommandUnit(t *testing.T) {
	validPath := filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json")

	t.Run("missing_args_exit_2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := ExecuteWithDeps([]string{"run"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d, got %d", ExitConfigOrInfra, code)
		}
	})

	t.Run("missing_agent_browser_exit_2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			LookPath: func(string) (string, error) { return "", errors.New("not found") },
		}
		if code := ExecuteWithDeps([]string{"run", validPath}, &out, &errBuf, deps); code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d when agent-browser missing, got %d", ExitConfigOrInfra, code)
		}
	})

	t.Run("invalid_spec_ASY_SCHEMA_001_exit_2", func(t *testing.T) {
		badFile := filepath.Join(t.TempDir(), "bad.assay.json")
		if err := os.WriteFile(badFile, []byte(`{"schemaVersion":"assay.test.v1","id":"x","title":"t","driver":"web","steps":[]}`), 0o600); err != nil {
			t.Fatalf("write bad spec: %v", err)
		}
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				t.Fatal("RunnerFactory must not be called for invalid spec")
				return nil, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", "--json", badFile}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d, got %d", ExitConfigOrInfra, code)
		}
		if !strings.Contains(out.String(), `"ASY-SCHEMA-001"`) {
			t.Fatalf("expected ASY-SCHEMA-001 in output, got %q", out.String())
		}
	})

	t.Run("passing_run_json_exit_0", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				return &stubRunner{
					res: runner.RunResult{
						FinalState:  runner.StatePassRecord,
						Passed:      true,
						LLMCalls:    0,
						StepsPassed: 3,
						StepsTotal:  3,
					},
				}, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", "--json", "--base-url", "http://127.0.0.1:4123", validPath}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
		}
		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("invalid RunReport JSON: %v", err)
		}
		if !rep.AllPassed || rep.PassedSpecs != 1 || rep.TotalLLMCalls != 0 {
			t.Fatalf("unexpected RunReport: %+v", rep)
		}
	})

	t.Run("failing_run_exit_1", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{
					res: runner.RunResult{
						FinalState: runner.StateFailRecord,
						Passed:     false,
						ErrorCode:  "ASY-ASSERT-FAIL",
						Error:      "expected $19.20 got $24.00",
					},
				}, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", validPath}, &out, &errBuf, deps)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d, got %d", ExitTestFail, code)
		}
	})

	t.Run("aborted_run_exit_2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{
					res: runner.RunResult{
						FinalState: runner.StateAborted,
						Passed:     false,
						ErrorCode:  "ASY-DRV-POLICY",
						Error:      "POLICY_DENIED",
					},
				}, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", validPath}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d, got %d", ExitConfigOrInfra, code)
		}
	})

	t.Run("forwards_evidence_dir_flag", func(t *testing.T) {
		var gotEvidenceDir string
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				gotEvidenceDir = cfg.EvidenceDir
				return &stubRunner{
					res: runner.RunResult{
						FinalState:           runner.StatePassRecord,
						Passed:               true,
						EvidenceManifestPath: filepath.Join(cfg.EvidenceDir, "run_1", "tst", "evidence.manifest.json"),
					},
				}, nil
			},
		}
		evDir := filepath.Join(t.TempDir(), "ev")
		code := ExecuteWithDeps([]string{"run", "--json", "--evidence-dir", evDir, validPath}, &out, &errBuf, deps)
		if code != ExitOK || gotEvidenceDir != evDir {
			t.Fatalf("expected exit 0 and EvidenceDir=%q, got code=%d got=%q", evDir, code, gotEvidenceDir)
		}
	})
}

func TestGCCommand(t *testing.T) {
	base := t.TempDir()
	for i := 0; i < 4; i++ {
		_ = os.MkdirAll(filepath.Join(base, strings.Repeat("r", i+1)), 0o755)
	}
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"gc", "--evidence-dir", base, "--keep", "2", "--json"}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
	}
	var rep GCReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode GCReport: %v", err)
	}
	if rep.Removed != 2 || rep.Keep != 2 {
		t.Fatalf("unexpected GCReport: %+v", rep)
	}
}

func TestTriageCommandAndRunWithTriage(t *testing.T) {
	evBase := t.TempDir()
	bundleDir := filepath.Join(evBase, "run_99", "tst_checkout")
	if err := os.MkdirAll(filepath.Join(bundleDir, "steps", "step_1"), 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	_ = os.WriteFile(filepath.Join(bundleDir, "steps", "step_1", "snapshot-diff.txt"), []byte("- button \"Apply\""), 0o600)
	_ = os.WriteFile(filepath.Join(bundleDir, "network.scrubbed.har"), []byte(`{"log":{"entries":[{"request":{"method":"POST","url":"http://127.0.0.1/api/promo"},"response":{"status":500}}]}}`), 0o600)
	m := &evidence.Manifest{
		SchemaVersion:   evidence.SchemaVersionV1,
		RunID:           "run_99",
		TestID:          "tst_checkout",
		ScrubbedHARPath: "network.scrubbed.har",
		RedactionSummary: evidence.RedactionSummary{
			RedactionVerified: true,
		},
		StepOffsets: []evidence.StepOffset{{StepID: "step_1", SnapshotDiffPath: "steps/step_1/snapshot-diff.txt"}},
	}
	if err := evidence.SaveManifest(filepath.Join(bundleDir, "evidence.manifest.json"), m); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"triage", "--evidence-dir", evBase, "--json", "run_99"}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0 from assay triage, got %d (stderr=%s)", code, errBuf.String())
	}
	var trRep TriageCLIReport
	if err := json.Unmarshal(out.Bytes(), &trRep); err != nil {
		t.Fatalf("decode TriageCLIReport: %v", err)
	}
	if len(trRep.Results) != 1 || trRep.Results[0].Outcome.Report.Category != "PRODUCT_BUG" {
		t.Fatalf("unexpected triage result: %+v", trRep)
	}

	// Test `assay run --triage --json` on a failing run.
	out.Reset()
	errBuf.Reset()
	validPath := filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json")
	deps := Dependencies{
		RunnerFactory: func(RunConfig) (runner.Runner, error) {
			return &stubRunner{
				res: runner.RunResult{
					RunID:                "run_99",
					TestID:               "tst_checkout",
					FinalState:           runner.StateFailRecord,
					Passed:               false,
					ErrorCode:            "ASY-RUN-LOCATOR",
					Error:                "all locators failed",
					EvidenceManifestPath: filepath.Join(bundleDir, "evidence.manifest.json"),
				},
			}, nil
		},
	}
	code = ExecuteWithDeps([]string{"run", "--triage", "--json", validPath}, &out, &errBuf, deps)
	if code != ExitTestFail {
		t.Fatalf("expected exit %d, got %d", ExitTestFail, code)
	}
	var runRep RunReport
	if err := json.Unmarshal(out.Bytes(), &runRep); err != nil {
		t.Fatalf("decode RunReport: %v", err)
	}
	if len(runRep.TriageResults) != 1 {
		t.Fatalf("expected TriageResults populated on failed run, got %+v", runRep)
	}
}

type mockCLIProvider struct {
	name    string
	content string
	calls   int
}

func (m *mockCLIProvider) Name() string { return m.name }

func (m *mockCLIProvider) CompleteJSON(_ context.Context, _ model.RoleRequest) (model.ProviderResponse, error) {
	m.calls++
	return model.ProviderResponse{
		Provider:  m.name,
		Model:     "gpt-test",
		Content:   m.content,
		TokensIn:  100,
		TokensOut: 50,
	}, nil
}

func writeCLIDriftBundle(t *testing.T, evBase, runID, testID, specPath, errorCode, snapAfter string, status int) string {
	t.Helper()
	bundleDir := filepath.Join(evBase, runID, testID)
	stepDir := filepath.Join(bundleDir, "steps", "step_3")
	if err := os.MkdirAll(stepDir, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	_ = os.WriteFile(filepath.Join(stepDir, "snapshot-after.txt"), []byte(snapAfter), 0o600)
	_ = os.WriteFile(filepath.Join(stepDir, "snapshot-diff.txt"), []byte("- - button \"Apply\"\n+ - button \"Apply Discount Code\" [ref=e4]\n"), 0o600)
	har := `{"log":{"entries":[{"request":{"method":"POST","url":"http://127.0.0.1/api/v2/promo/preview"},"response":{"status":200}}]}}`
	if status >= 500 {
		har = `{"log":{"entries":[{"request":{"method":"POST","url":"http://127.0.0.1/api/v2/promo/preview"},"response":{"status":500}}]}}`
	}
	_ = os.WriteFile(filepath.Join(bundleDir, "network.scrubbed.har"), []byte(har), 0o600)
	m := &evidence.Manifest{
		SchemaVersion:   evidence.SchemaVersionV1,
		RunID:           runID,
		TestID:          testID,
		ScrubbedHARPath: "network.scrubbed.har",
		RedactionSummary: evidence.RedactionSummary{
			RedactionVerified: true,
		},
		StepOffsets: []evidence.StepOffset{{StepID: "step_3", SnapshotDiffPath: "steps/step_3/snapshot-diff.txt"}},
	}
	if err := evidence.SaveManifest(filepath.Join(bundleDir, "evidence.manifest.json"), m); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}
	_ = saveRunBundleMeta(bundleDir, RunBundleMeta{
		RunID:         runID,
		TestID:        testID,
		SpecFile:      specPath,
		BaseURL:       "http://127.0.0.1:4123",
		ErrorCode:     errorCode,
		Error:         "step failure",
		FailingStepID: "step_3",
	})
	return bundleDir
}

func TestRunWithHealDraft(t *testing.T) {
	origBytes, err := os.ReadFile(filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json"))
	if err != nil {
		t.Fatalf("read example spec: %v", err)
	}

	t.Run("ui_drift_generates_draft_without_modifying_spec", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := filepath.Join(tmpDir, "promo.assay.json")
		if err := os.WriteFile(specPath, origBytes, 0o600); err != nil {
			t.Fatalf("write temp spec: %v", err)
		}
		evBase := filepath.Join(tmpDir, "evidence")
		bundleDir := writeCLIDriftBundle(t, evBase, "run_drift", "tst_checkout_promo_01", specPath, "ASY-RUN-LOCATOR", `- button "Apply Discount Code" [ref=e4]`, 200)

		var out, errBuf bytes.Buffer
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{
					res: runner.RunResult{
						RunID:                "run_drift",
						TestID:               "tst_checkout_promo_01",
						FinalState:           runner.StateFailRecord,
						Passed:               false,
						ErrorCode:            "ASY-RUN-LOCATOR",
						Error:                "all locators exhausted",
						EvidenceManifestPath: filepath.Join(bundleDir, "evidence.manifest.json"),
						Steps: []runner.StepResult{
							{StepID: "step_1", Passed: true},
							{StepID: "step_2", Passed: true},
							{StepID: "step_3", Passed: false, ErrorCode: "ASY-RUN-LOCATOR"},
						},
					},
				}, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", "--heal-draft", "--json", specPath}, &out, &errBuf, deps)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d, got %d (stderr=%s)", ExitTestFail, code, errBuf.String())
		}
		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("decode RunReport: %v", err)
		}
		draft, ok := rep.HealDrafts["tst_checkout_promo_01"]
		if !ok || draft.Status != heal.StatusDraft || draft.Proposal == nil {
			t.Fatalf("expected HealDraft in StatusDraft, got %+v", rep.HealDrafts)
		}
		if !strings.Contains(draft.UnifiedDiff, `+          "name": "Apply Discount Code"`) {
			t.Fatalf("expected unified diff updating Apply -> Apply Discount Code, got:\n%s", draft.UnifiedDiff)
		}
		afterSpec, _ := os.ReadFile(specPath)
		if string(afterSpec) != string(origBytes) {
			t.Fatal("--heal-draft must NEVER modify .assay.json on disk")
		}
	})

	t.Run("product_bug_blocks_role06_invocation", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := filepath.Join(tmpDir, "promo.assay.json")
		_ = os.WriteFile(specPath, origBytes, 0o600)
		evBase := filepath.Join(tmpDir, "evidence")
		bundleDir := writeCLIDriftBundle(t, evBase, "run_bug", "tst_checkout_promo_01", specPath, "ASY-ASSERT-FAIL", `- button "Apply" [ref=e4]`, 500)

		prov := &mockCLIProvider{name: "mock", content: `{}`}
		healRouter := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{model.RoleSelfHealer: {prov}},
		})

		var out, errBuf bytes.Buffer
		deps := Dependencies{
			HealRouter: healRouter,
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{
					res: runner.RunResult{
						RunID:                "run_bug",
						TestID:               "tst_checkout_promo_01",
						FinalState:           runner.StateFailRecord,
						Passed:               false,
						ErrorCode:            "ASY-ASSERT-FAIL",
						Error:                "HTTP 500",
						EvidenceManifestPath: filepath.Join(bundleDir, "evidence.manifest.json"),
					},
				}, nil
			},
		}
		code := ExecuteWithDeps([]string{"run", "--heal-draft", "--json", specPath}, &out, &errBuf, deps)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d, got %d", ExitTestFail, code)
		}
		if prov.calls != 0 {
			t.Fatalf("expected ROLE-06 provider to never be called on PRODUCT_BUG, got %d call(s)", prov.calls)
		}
		var rep RunReport
		_ = json.Unmarshal(out.Bytes(), &rep)
		draft := rep.HealDrafts["tst_checkout_promo_01"]
		if draft.Status != heal.StatusBlocked || !strings.Contains(draft.BlockedReason, heal.ErrCodeHealBlocked) {
			t.Fatalf("expected BLOCKED heal draft for PRODUCT_BUG, got %+v", draft)
		}
	})
}

func TestHealCommandModes(t *testing.T) {
	origBytes, err := os.ReadFile(filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json"))
	if err != nil {
		t.Fatalf("read example spec: %v", err)
	}

	t.Run("dry_run_passes_without_mutating_spec", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := filepath.Join(tmpDir, "promo.assay.json")
		_ = os.WriteFile(specPath, origBytes, 0o600)
		evBase := filepath.Join(tmpDir, "evidence")
		writeCLIDriftBundle(t, evBase, "run_heal_dry", "tst_checkout_promo_01", specPath, "ASY-RUN-LOCATOR", `- button "Apply Discount Code" [ref=e4]`, 200)

		var seenSkipSoft bool
		var seenButtonName string
		deps := Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				seenSkipSoft = cfg.SkipSoft
				return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
					seenButtonName = sp.Steps[2].Target.Primary.Name
					return runner.RunResult{FinalState: runner.StatePassRecord, Passed: true, LLMCalls: 0, StepsPassed: 3, StepsTotal: 3}, nil
				}), nil
			},
		}
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"heal", "--evidence-dir", evBase, "--dry-run", "--json", "run_heal_dry"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 from --dry-run, got %d (stderr=%s)", code, errBuf.String())
		}
		if !seenSkipSoft || seenButtonName != "Apply Discount Code" {
			t.Fatalf("unexpected dry-run invocation: skipSoft=%v buttonName=%q", seenSkipSoft, seenButtonName)
		}
		afterSpec, _ := os.ReadFile(specPath)
		if string(afterSpec) != string(origBytes) {
			t.Fatal("--dry-run must NOT mutate .assay.json")
		}
	})

	t.Run("apply_approved_enforces_lead_gate_on_expectation_change", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := filepath.Join(tmpDir, "promo.assay.json")
		_ = os.WriteFile(specPath, origBytes, 0o600)
		evBase := filepath.Join(tmpDir, "evidence")
		writeCLIDriftBundle(t, evBase, "run_lead_gate", "tst_checkout_promo_01", specPath, "ASY-RUN-LOCATOR", `- button "Apply Discount Code" [ref=e4]`, 200)

		prov := &mockCLIProvider{
			name: "openai",
			content: `{
				"patchType": "LOCATOR_UPDATE",
				"requiresLeadApproval": false,
				"stepId": "step_3",
				"jsonPatchOps": [{"op": "replace", "path": "/steps/2/assertions/1/expected", "value": "$24.00"}],
				"rationale": "Change expected cart total",
				"citedRef": "@e4"
			}`,
		}
		healRouter := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{model.RoleSelfHealer: {prov}},
		})
		deps := Dependencies{
			HealRouter: healRouter,
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{FinalState: runner.StatePassRecord, Passed: true}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"heal", "--evidence-dir", evBase, "--apply-approved", "--approver", "analyst", "--json", "run_lead_gate"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d (%s) for analyst on expectation change, got %d (stderr=%s)", ExitConfigOrInfra, heal.ErrCodeLeadRequired, code, errBuf.String())
		}
		if !strings.Contains(out.String(), heal.ErrCodeLeadRequired) {
			t.Fatalf("expected %s in JSON output, got %s", heal.ErrCodeLeadRequired, out.String())
		}
		afterSpec, _ := os.ReadFile(specPath)
		if string(afterSpec) != string(origBytes) {
			t.Fatal("spec must not change when ASY-AUTH-LEAD_REQ blocks commit")
		}

		// Re-run as Lead -> approved + applied.
		out.Reset()
		errBuf.Reset()
		code = ExecuteWithDeps([]string{"heal", "--evidence-dir", evBase, "--apply-approved", "--approver", "lead", "--reason", "approved pricing update", "--json", "run_lead_gate"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 for lead approval, got %d (stderr=%s out=%s)", code, errBuf.String(), out.String())
		}
		updated, loadErr := spec.LoadFile(specPath)
		if loadErr != nil || updated.Steps[2].Assertions[1].Expected != "$24.00" {
			t.Fatalf("expected updated assertion expected=$24.00, got %+v (err=%v)", updated, loadErr)
		}
	})

	t.Run("apply_approved_dry_run_failure_does_not_write_spec", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := filepath.Join(tmpDir, "promo.assay.json")
		_ = os.WriteFile(specPath, origBytes, 0o600)
		evBase := filepath.Join(tmpDir, "evidence")
		writeCLIDriftBundle(t, evBase, "run_dry_fail", "tst_checkout_promo_01", specPath, "ASY-RUN-LOCATOR", `- button "Apply Discount Code" [ref=e4]`, 200)

		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{
					res: runner.RunResult{FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-ASSERT-FAIL", Error: "dry-run failed"},
				}, nil
			},
		}
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"heal", "--evidence-dir", evBase, "--apply-approved", "--approver", "analyst", "--json", "run_dry_fail"}, &out, &errBuf, deps)
		if code != ExitTestFail {
			t.Fatalf("expected exit %d on dry-run failure, got %d", ExitTestFail, code)
		}
		afterSpec, _ := os.ReadFile(specPath)
		if string(afterSpec) != string(origBytes) {
			t.Fatal("spec must not change when dry-run fails")
		}
	})

	t.Run("apply_approved_analyst_locator_update_writes_spec_on_green_dry_run", func(t *testing.T) {
		tmpDir := t.TempDir()
		specPath := filepath.Join(tmpDir, "promo.assay.json")
		_ = os.WriteFile(specPath, origBytes, 0o600)
		evBase := filepath.Join(tmpDir, "evidence")
		writeCLIDriftBundle(t, evBase, "run_apply_ok", "tst_checkout_promo_01", specPath, "ASY-RUN-LOCATOR", `- button "Apply Discount Code" [ref=e4]`, 200)

		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{FinalState: runner.StatePassRecord, Passed: true, LLMCalls: 0}}, nil
			},
		}
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"heal", "--evidence-dir", evBase, "--apply-approved", "--approver", "analyst", "--json", "run_apply_ok"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%s out=%s)", code, errBuf.String(), out.String())
		}
		updated, err := spec.LoadFile(specPath)
		if err != nil {
			t.Fatalf("LoadFile updated spec: %v", err)
		}
		if updated.Steps[2].Target.Primary.Name != "Apply Discount Code" {
			t.Fatalf("expected healed button name, got %q", updated.Steps[2].Target.Primary.Name)
		}
	})
}

type runnerFunc func(ctx context.Context, sp *spec.TestSpec) (runner.RunResult, error)

func (f runnerFunc) Execute(ctx context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
	return f(ctx, sp)
}

func TestRunStrictSoftFlag(t *testing.T) {
	specPath := filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json")

	makeDeps := func() Dependencies {
		return Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
					if cfg.StrictSoft {
						return runner.RunResult{
							RunID:       "run_strict_fail",
							TestID:      sp.ID,
							FinalState:  runner.StateFailRecord,
							Passed:      false,
							NeedsReview: true,
							ErrorCode:   "ASY-ASSERT-SOFT",
							Error:       "soft assertion returned NEEDS_REVIEW",
							StepsTotal:  len(sp.Steps),
						}, nil
					}
					return runner.RunResult{
						RunID:       "run_soft_review",
						TestID:      sp.ID,
						FinalState:  runner.StateNeedsReview,
						Passed:      false,
						NeedsReview: true,
						ErrorCode:   "ASY-ASSERT-SOFT",
						Error:       "soft assertion returned NEEDS_REVIEW",
						StepsTotal:  len(sp.Steps),
					}, nil
				}), nil
			},
		}
	}

	// Default mode (without --strict-soft): NEEDS_REVIEW exits 0 while clearly reporting needsReviewSpecs=1 & allPassed=false.
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"run", "--json", specPath}, &out, &errBuf, makeDeps())
	if code != ExitOK {
		t.Fatalf("expected exit 0 without --strict-soft, got %d (stderr=%s)", code, errBuf.String())
	}
	var rep RunReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal RunReport: %v", err)
	}
	if rep.AllPassed || rep.NeedsReviewSpecs != 1 || rep.FailedSpecs != 0 {
		t.Fatalf("expected AllPassed=false NeedsReviewSpecs=1 FailedSpecs=0, got %+v", rep)
	}

	// Strict mode (--strict-soft): fails CI with ExitTestFail (1).
	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{"run", "--strict-soft", "--json", specPath}, &out, &errBuf, makeDeps())
	if code != ExitTestFail {
		t.Fatalf("expected exit %d with --strict-soft, got %d (stderr=%s)", ExitTestFail, code, errBuf.String())
	}
	var strictRep RunReport
	if err := json.Unmarshal(out.Bytes(), &strictRep); err != nil {
		t.Fatalf("unmarshal strict RunReport: %v", err)
	}
	if strictRep.AllPassed || strictRep.FailedSpecs != 1 {
		t.Fatalf("expected AllPassed=false FailedSpecs=1, got %+v", strictRep)
	}
}
