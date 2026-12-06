package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/triage"
	"github.com/assay-qa/assay/internal/verifier"
)

func seedQuarantinedTest(t *testing.T, flakePath, testID string) {
	t.Helper()
	st := triage.NewFileFlakeStore(flakePath, triage.DefaultFlakeWindow)
	for i := 0; i < triage.ConsecutiveFlakyPassLimit; i++ {
		if _, err := st.RecordRun(triage.RunObservation{
			RunID:       fmt.Sprintf("seed_%s_%d", testID, i),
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

func TestPRSummaryMarkdownFailingWithTriageAndCoverage(t *testing.T) {
	tmpDir := t.TempDir()
	passSpec := writeValidSpecFixture(t, tmpDir, "pass.assay.json", "tst_pass_ac1", []string{"CHK-1#AC-1"})
	failSpec := writeValidSpecFixture(t, tmpDir, "fail.assay.json", "tst_fail_ac2", []string{"CHK-1#AC-2"})
	flakySpec := writeValidSpecFixture(t, tmpDir, "flaky.assay.json", "tst_flaky_ac3", []string{"CHK-1#AC-3"})

	flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")
	seedQuarantinedTest(t, flakePath, "tst_flaky_ac3")

	summaryPath := filepath.Join(tmpDir, "reports", "pr-summary.md")
	deps := Dependencies{
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			switch {
			case strings.HasSuffix(cfg.SpecFile, "pass.assay.json"):
				return &stubRunner{res: runner.RunResult{
					RunID:       "r_pass",
					TestID:      "tst_pass_ac1",
					FinalState:  runner.StatePassRecord,
					Passed:      true,
					StepsPassed: 1,
					StepsTotal:  1,
					LLMCalls:    0,
					LLMCostUSD:  0,
				}}, nil
			case strings.HasSuffix(cfg.SpecFile, "fail.assay.json"):
				return &stubRunner{res: runner.RunResult{
					RunID:       "r_fail",
					TestID:      "tst_fail_ac2",
					FinalState:  runner.StateFailRecord,
					Passed:      false,
					ErrorCode:   "ASY-ASSERT-FAIL",
					Error:       "promo discount not applied",
					StepsPassed: 1,
					StepsTotal:  2,
					LLMCalls:    1,
					LLMCostUSD:  0.0125,
					Steps: []runner.StepResult{
						{StepID: "s1", Order: 1, Intent: "Open checkout", Action: "open", State: runner.StatePassRecord, Passed: true},
						{
							StepID:    "s2",
							Order:     2,
							Intent:    "Submit promo code",
							Action:    "click",
							State:     runner.StateFailRecord,
							Passed:    false,
							ErrorCode: "ASY-ASSERT-FAIL",
							Assertions: []verifier.AssertionResult{
								{
									AssertionID: "a_total",
									Kind:        "text_equals",
									Verdict:     verifier.VerdictFail,
									Expected:    "$19.20",
									Actual:      "$24.00",
									Error:       "expected $19.20, got $24.00",
								},
							},
						},
					},
				}}, nil
			default:
				return &stubRunner{res: runner.RunResult{
					RunID:      "r_flaky",
					TestID:     "tst_flaky_ac3",
					FinalState: runner.StateFailRecord,
					Passed:     false,
					ErrorCode:  "ASY-DRV-TIMEOUT",
					Error:      "timed out waiting for element",
					Steps: []runner.StepResult{
						{StepID: "s1", Order: 1, Intent: "Wait for banner", Action: "wait", State: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-DRV-TIMEOUT"},
					},
				}}, nil
			}
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"run",
		"--base-url", "https://staging.example.com",
		"--triage",
		"--flake-store", flakePath,
		"--allow-quarantined-pass",
		"--pr-summary", summaryPath,
		"--json",
		passSpec, failSpec, flakySpec,
	}, &out, &errBuf, deps)
	if code != ExitTestFail {
		t.Fatalf("expected exit %d (active failure present), got %d (stderr=%s)", ExitTestFail, code, errBuf.String())
	}

	var rep RunReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode RunReport: %v", err)
	}
	if rep.PassedSpecs != 1 || rep.FailedSpecs != 2 || rep.QuarantinedFailedSpecs != 1 {
		t.Fatalf("unexpected RunReport counts: %+v", rep)
	}
	if rep.ACCoveragePct == nil || math.Abs(*rep.ACCoveragePct-33.3) > 0.2 {
		t.Fatalf("expected acCoveragePct ~33.3, got %v", rep.ACCoveragePct)
	}

	mdBytes, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read pr-summary: %v", err)
	}
	md := string(mdBytes)

	if !strings.HasPrefix(md, PRSummaryCommentMarker+"\n") {
		t.Fatalf("expected sticky PR comment marker %q at top, got:\n%s", PRSummaryCommentMarker, md)
	}
	expectedSnippets := []string{
		"## Assay QA Summary — FAILED",
		"| 1 | 2 | 1 (failed) | 0 | 0 | 33.3% (1/3) | $0.0125 (1 calls) |",
		"`tst_fail_ac2`",
		"`s2`: Submit promo code (`ASY-ASSERT-FAIL`) — expected $19.20, got $24.00",
		"`[PRODUCT_BUG]`",
		"`tst_flaky_ac3` (quarantined)",
		"`[FLAKE]`",
		"fail.assay.json --base-url https://staging.example.com --step s2",
		"flaky.assay.json --base-url https://staging.example.com --step s1",
	}
	for _, want := range expectedSnippets {
		if !strings.Contains(md, want) {
			t.Errorf("PR summary missing %q.\nFull Markdown:\n%s", want, md)
		}
	}
}

func TestPRSummaryMarkdownAllPassedAndQuarantinedOnly(t *testing.T) {
	t.Run("all_passed_renders_passed_status_and_suite_repro", func(t *testing.T) {
		tmpDir := t.TempDir()
		okSpec := writeValidSpecFixture(t, tmpDir, "ok.assay.json", "tst_ok_ac1", []string{"CHK-1#AC-1"})
		summaryPath := filepath.Join(tmpDir, "summary.md")

		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{
					RunID:       "r_ok",
					TestID:      "tst_ok_ac1",
					FinalState:  runner.StatePassRecord,
					Passed:      true,
					StepsPassed: 1,
					StepsTotal:  1,
				}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--base-url", "https://preview.example.com",
			"--pr-summary", summaryPath,
			"--json",
			okSpec,
		}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
		}

		mdBytes, err := os.ReadFile(summaryPath)
		if err != nil {
			t.Fatalf("read summary: %v", err)
		}
		md := string(mdBytes)
		for _, want := range []string{
			"## Assay QA Summary — PASSED",
			"100.0% (1/1)",
			"### Local Repro",
			"ok.assay.json --base-url https://preview.example.com",
		} {
			if !strings.Contains(md, want) {
				t.Errorf("expected %q in green summary:\n%s", want, md)
			}
		}
	})

	t.Run("quarantined_only_renders_quarantined_status_with_exit_3", func(t *testing.T) {
		tmpDir := t.TempDir()
		flakySpec := writeValidSpecFixture(t, tmpDir, "flaky.assay.json", "tst_q_01", []string{"CHK-2#AC-1"})
		flakePath := filepath.Join(tmpDir, ".assay", "flakes.json")
		seedQuarantinedTest(t, flakePath, "tst_q_01")

		summaryPath := filepath.Join(tmpDir, "quarantined.md")
		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{
					RunID:      "r_q",
					TestID:     "tst_q_01",
					FinalState: runner.StateFailRecord,
					Passed:     false,
					ErrorCode:  "ASY-DRV-TIMEOUT",
					Error:      "transient selector timeout",
				}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--flake-store", flakePath,
			"--allow-quarantined-pass",
			"--pr-summary", summaryPath,
			"--json",
			flakySpec,
		}, &out, &errBuf, deps)
		if code != ExitQuarantinedOnly {
			t.Fatalf("expected exit %d, got %d (stderr=%s)", ExitQuarantinedOnly, code, errBuf.String())
		}

		mdBytes, err := os.ReadFile(summaryPath)
		if err != nil {
			t.Fatalf("read summary: %v", err)
		}
		md := string(mdBytes)
		if !strings.Contains(md, "## Assay QA Summary — QUARANTINED") {
			t.Fatalf("expected QUARANTINED status header, got:\n%s", md)
		}
		if !strings.Contains(md, "| `tst_q_01` (quarantined) | QUARANTINED |") {
			t.Fatalf("expected QUARANTINED failure row, got:\n%s", md)
		}
	})

	t.Run("flaky_pass_renders_flaky_status_and_section", func(t *testing.T) {
		tmpDir := t.TempDir()
		flakyPassSpec := writeValidSpecFixture(t, tmpDir, "flaky-pass.assay.json", "tst_fp_01", []string{"CHK-3#AC-1"})
		summaryPath := filepath.Join(tmpDir, "flaky-pass.md")

		deps := Dependencies{
			RunnerFactory: func(RunConfig) (runner.Runner, error) {
				return &stubRunner{res: runner.RunResult{
					RunID:           "r_fp",
					TestID:          "tst_fp_01",
					FinalState:      runner.StatePassRecord,
					Passed:          true,
					FlakyPass:       true,
					TestRetriesUsed: 1,
					StepsPassed:     1,
					StepsTotal:      1,
				}}, nil
			},
		}

		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--retries", "1",
			"--pr-summary", summaryPath,
			"--json",
			flakyPassSpec,
		}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 for FLAKY_PASS, got %d (stderr=%s)", code, errBuf.String())
		}

		mdBytes, err := os.ReadFile(summaryPath)
		if err != nil {
			t.Fatalf("read summary: %v", err)
		}
		md := string(mdBytes)
		for _, want := range []string{
			"## Assay QA Summary — FLAKY_PASS",
			"1 (1 flaky)",
			"### Flaky Passes",
			"`tst_fp_01`: `FLAKY_PASS` (recovered after 1 retry(s))",
		} {
			if !strings.Contains(md, want) {
				t.Errorf("expected %q in FLAKY_PASS summary:\n%s", want, md)
			}
		}
	})
}

func TestRenderPRSummaryIncludesContactSheetAndEvidencePreview(t *testing.T) {
	tmpDir := t.TempDir()
	manifestPath := filepath.Join(tmpDir, "evidence.manifest.json")
	writeTestFile(t, manifestPath, `{
  "schemaVersion": "evidence.manifest.v1",
  "runId": "run_cs_1",
  "testId": "tst_cs_01",
  "videoPath": "video.webm",
  "contactSheetPath": "contact-sheet.png",
  "redactionSummary": {
    "harHeadersScrubbedCount": 4,
    "screenshotBoxesMaskedCount": 2,
    "redactionVerified": true
  },
  "stepOffsets": [
    {
      "stepId": "step_3",
      "videoOffsetMs": 820,
      "screenshotPath": "steps/step_3/screenshot-fail.png"
    }
  ]
}`)

	report := RunReport{
		TotalSpecs:  1,
		PassedSpecs: 1,
		Results: []runner.RunResult{
			{
				RunID:                "run_cs_1",
				TestID:               "tst_cs_01",
				Passed:               true,
				EvidenceManifestPath: manifestPath,
			},
		},
	}

	md := RenderPRSummaryMarkdown(report, nil, PRSummaryOptions{
		Env:                  "staging",
		EvidenceArtifactName: "assay-evidence-pr-49",
	})

	for _, want := range []string{
		"### Contact-Sheet & Evidence Preview",
		"| `tst_cs_01` | `contact-sheet.png`, `steps/step_3/screenshot-fail.png` | `video.webm` | 4 headers, 2 masks | `assay-evidence-pr-49` |",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in rendered PR summary markdown:\n%s", want, md)
		}
	}
}

func TestActionYAMLContract(t *testing.T) {
	actionPath := filepath.Join("..", "..", "action.yml")
	raw, err := os.ReadFile(actionPath)
	if err != nil {
		t.Fatalf("read action.yml: %v", err)
	}
	content := string(raw)

	sections := parseActionSections(content)

	if got := strings.Trim(sections.runsUsing, `"' `); got != "composite" {
		t.Fatalf("expected runs.using == composite, got %q", sections.runsUsing)
	}

	requiredInputs := map[string]string{
		"suite":           "tests/**/*.assay.json",
		"env":             "staging",
		"base-url":        "",
		"parallel":        "4",
		"triage-on-fail":  "true",
		"post-pr-comment": "true",
		"api-key-secret":  "",
		"allowed-domains": "",
		"action-policy":   "",
		"retries":         "0",
	}
	for name, wantDefault := range requiredInputs {
		meta, ok := sections.inputs[name]
		if !ok {
			t.Fatalf("action.yml missing required canonical input %q", name)
		}
		if meta.defaultVal != wantDefault {
			t.Errorf("input %q default mismatch: got %q, want %q", name, meta.defaultVal, wantDefault)
		}
	}

	requiredOutputs := []string{
		"status",
		"pass-count",
		"fail-count",
		"ac-coverage-pct",
		"llm-cost-usd",
		"evidence-artifact-name",
	}
	for _, name := range requiredOutputs {
		val, ok := sections.outputs[name]
		if !ok {
			t.Fatalf("action.yml missing required canonical output %q", name)
		}
		if !strings.Contains(val, "steps.run.outputs."+name) {
			t.Errorf("output %q value %q should wire to steps.run.outputs.%s", name, val, name)
		}
	}

	requiredContractSnippets := []string{
		"--pr-summary",
		"--evidence-dir",
		"--env",
		"--allowed-domains",
		"--action-policy",
		"--retries",
		"actions/upload-artifact@v4",
		"steps.run.outputs.evidence-artifact-name",
		"actions/github-script@v7",
		"inputs.post-pr-comment == 'true' && github.event_name == 'pull_request'",
		PRSummaryCommentMarker,
		"updateComment",
		"createComment",
	}
	for _, want := range requiredContractSnippets {
		if !strings.Contains(content, want) {
			t.Errorf("action.yml missing required contract element %q", want)
		}
	}

	// Ensure no bash run block interpolates ${{ inputs.* }} directly (inputs must pass through env:).
	if hasUnsafeInputInterpolationInRun(content) {
		t.Fatalf("action.yml must pass inputs via env: rather than interpolating ${{ inputs.* }} directly inside run: blocks")
	}
}

type actionInputMeta struct {
	defaultVal string
}

type parsedActionYAML struct {
	inputs    map[string]actionInputMeta
	outputs   map[string]string
	runsUsing string
}

func parseActionSections(src string) parsedActionYAML {
	res := parsedActionYAML{
		inputs:  make(map[string]actionInputMeta),
		outputs: make(map[string]string),
	}

	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	section := ""
	currentKey := ""

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " "))

		if indent == 0 && strings.HasSuffix(trimmed, ":") {
			section = strings.TrimSuffix(trimmed, ":")
			currentKey = ""
			continue
		}

		switch section {
		case "inputs":
			if indent == 2 && strings.HasSuffix(trimmed, ":") {
				currentKey = strings.TrimSuffix(trimmed, ":")
				if _, exists := res.inputs[currentKey]; !exists {
					res.inputs[currentKey] = actionInputMeta{}
				}
			} else if indent == 4 && currentKey != "" && strings.HasPrefix(trimmed, "default:") {
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "default:"))
				val = strings.Trim(val, `"'`)
				meta := res.inputs[currentKey]
				meta.defaultVal = val
				res.inputs[currentKey] = meta
			}
		case "outputs":
			if indent == 2 && strings.HasSuffix(trimmed, ":") {
				currentKey = strings.TrimSuffix(trimmed, ":")
				if _, exists := res.outputs[currentKey]; !exists {
					res.outputs[currentKey] = ""
				}
			} else if indent == 4 && currentKey != "" && strings.HasPrefix(trimmed, "value:") {
				val := strings.TrimSpace(strings.TrimPrefix(trimmed, "value:"))
				res.outputs[currentKey] = strings.Trim(val, `"'`)
			}
		case "runs":
			if indent == 2 && strings.HasPrefix(trimmed, "using:") {
				res.runsUsing = strings.TrimSpace(strings.TrimPrefix(trimmed, "using:"))
			}
		}
	}
	return res
}

func hasUnsafeInputInterpolationInRun(src string) bool {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	inRunBlock := false
	runBlockIndent := 0
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		indent := len(rawLine) - len(strings.TrimLeft(rawLine, " "))
		if inRunBlock {
			if trimmed != "" && indent <= runBlockIndent {
				inRunBlock = false
			} else if strings.Contains(rawLine, "${{ inputs.") {
				return true
			}
		}
		if !inRunBlock && strings.HasPrefix(trimmed, "run:") {
			after := strings.TrimSpace(strings.TrimPrefix(trimmed, "run:"))
			if strings.HasPrefix(after, "|") || strings.HasPrefix(after, ">") {
				inRunBlock = true
				runBlockIndent = indent
			} else if strings.Contains(after, "${{ inputs.") {
				return true
			}
		}
	}
	return false
}
