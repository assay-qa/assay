package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/triage"
)

func TestCoverageCLIFlagsFailUncoveredAndSync(t *testing.T) {
	workDir := t.TempDir()
	acPath := filepath.Join(workDir, "acs.json")
	if err := os.WriteFile(acPath, []byte(`{"id":"PAY-142","acceptanceCriteria":["AC-1: Valid coupon passes","AC-2: Missing test uncovered"]}`), 0o600); err != nil {
		t.Fatalf("write ac file: %v", err)
	}
	specDir := filepath.Join(workDir, "tests")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatalf("mkdir tests: %v", err)
	}
	specJSON := `{
  "schemaVersion": "assay.test.v1",
  "id": "tst_cov_1",
  "title": "Valid coupon test",
  "driver": "web",
  "metadata": { "acRefs": ["PAY-142#AC-1"] },
  "steps": [
    {
      "id": "step_1", "order": 1, "intent": "Open", "driverTarget": "web", "action": "open",
      "input": {"url": "{{BASE_URL}}"},
      "assertions": [{"id":"a1","mode":"hard","kind":"visible","acClauseId":"PAY-142#AC-1"}]
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(specDir, "coupon.assay.json"), []byte(specJSON), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	flakePath := filepath.Join(workDir, ".assay", "flakes.json")
	store := triage.NewFileFlakeStore(flakePath, 20)
	_, _ = store.RecordRun(triage.RunObservation{RunID: "r1", TestID: "tst_cov_1", Passed: true})

	// 1. Default JSON output returns ExitOK even when uncovered > 0.
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"coverage",
		"--ac-file", acPath,
		"--dir", workDir,
		"--flake-store", flakePath,
		"--json",
	}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected ExitOK, got %d (stderr=%s)", code, errBuf.String())
	}
	var matrix coverage.Matrix
	if err := json.Unmarshal(out.Bytes(), &matrix); err != nil {
		t.Fatalf("unmarshal coverage JSON: %v", err)
	}
	if matrix.Summary.CoveredPassing != 1 || matrix.Summary.Uncovered != 1 {
		t.Fatalf("expected 1 passing and 1 uncovered, got %+v", matrix.Summary)
	}

	// 2. --fail-uncovered exits 1 when any AC is UNCOVERED.
	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{
		"coverage",
		"--ac-file", acPath,
		"--dir", workDir,
		"--flake-store", flakePath,
		"--fail-uncovered",
	}, &out, &errBuf, Dependencies{})
	if code != ExitTestFail {
		t.Fatalf("expected ExitTestFail (%d) with --fail-uncovered, got %d", ExitTestFail, code)
	}
	if !strings.Contains(out.String(), "COVERED_PASSING") || !strings.Contains(out.String(), "UNCOVERED") {
		t.Fatalf("unexpected human table:\n%s", out.String())
	}

	// 3. --sync with injected CoverageSync merges remote ACs.
	out.Reset()
	errBuf.Reset()
	depsSync := Dependencies{
		CoverageSync: func(context.Context) ([]coverage.AcceptanceCriterion, error) {
			return []coverage.AcceptanceCriterion{{ID: "SYNC-1#AC-1", StoryID: "SYNC-1", Text: "Remote AC", Source: "jira:SYNC-1"}}, nil
		},
	}
	code = ExecuteWithDeps([]string{"coverage", "--dir", workDir, "--sync", "--json"}, &out, &errBuf, depsSync)
	if code != ExitOK || !strings.Contains(out.String(), "SYNC-1#AC-1") {
		t.Fatalf("expected synced AC in output, code=%d out=%s err=%s", code, out.String(), errBuf.String())
	}

	// 4. --sync without credentials fails with ExitConfigOrInfra.
	out.Reset()
	errBuf.Reset()
	t.Setenv("ASSAY_JIRA_URL", "")
	t.Setenv("ASSAY_JIRA_TOKEN", "")
	t.Setenv("ASSAY_LINEAR_API_KEY", "")
	if code := ExecuteWithDeps([]string{"coverage", "--sync"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected ExitConfigOrInfra (%d) without sync credentials, got %d", ExitConfigOrInfra, code)
	}
}
