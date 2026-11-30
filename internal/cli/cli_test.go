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
	if code := ExecuteWithDeps([]string{"studio"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for planned stub, got %d", ExitConfigOrInfra, code)
	}
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"bogus"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for unknown command, got %d", ExitConfigOrInfra, code)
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
