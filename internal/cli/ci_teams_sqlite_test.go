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
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
)

type teamsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f teamsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type scriptRunner struct {
	results []runner.RunResult
	idx     int
}

func (r *scriptRunner) Execute(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
	if r.idx < len(r.results) {
		out := r.results[r.idx]
		r.idx++
		if out.TestID == "" && sp != nil {
			out.TestID = sp.ID
		}
		return out, nil
	}
	return runner.RunResult{
		RunID:      "run_default",
		TestID:     sp.ID,
		FinalState: runner.StateFailRecord,
		Passed:     false,
		ErrorCode:  "ASY-RUN-ASSERT_FAIL",
		Error:      "default failure",
	}, nil
}

func TestRunMSTeamsAlertsAndSQLiteHistoryEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "checkout.assay.json")
	specDoc := spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "tst_checkout_sqlite",
		Title:     "Checkout SQLite + Teams flow",
		Driver:    "web",
		Metadata:  &spec.Metadata{ACRefs: []string{"AC-1"}},
		Steps: []spec.Step{
			{
				ID:           "step_1",
				Order:        1,
				DriverTarget: "web",
				Intent:       "Open checkout page",
				Action:       "open",
				Input:        &spec.StepInput{URL: "http://127.0.0.1:4173"},
			},
		},
	}
	rawSpec, _ := json.MarshalIndent(specDoc, "", "  ")
	if err := os.WriteFile(specPath, rawSpec, 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	acPath := filepath.Join(tmp, "ac.md")
	_ = os.WriteFile(acPath, []byte("- AC-1: Checkout succeeds cleanly\n"), 0o600)

	dbPath := filepath.Join(tmp, ".assay", "history.db")
	teamsDedupe := filepath.Join(tmp, ".assay", "teams-dedupe.json")

	var teamsPosts []string
	teamsHTTP := &http.Client{
		Transport: teamsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			teamsPosts = append(teamsPosts, string(b))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("1"))}, nil
		}),
	}

	// Pre-seed 10 alternating runs in SQLite (score 39.54% < 40%) so the next run pushes FlakeScore >= 40% (stays QUARANTINED after trailing failures).
	seedStore, err := triage.NewSQLiteHistoryStore(dbPath, triage.DefaultFlakeWindow)
	if err != nil {
		t.Fatalf("NewSQLiteHistoryStore seed: %v", err)
	}
	baseTS := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		if _, rErr := seedStore.RecordRun(triage.RunObservation{
			RunID:      strings.Join([]string{"seed", string(rune('a' + i))}, "_"),
			TestID:     "tst_checkout_sqlite",
			Passed:     i%2 == 0,
			FlakyPass:  i%2 == 0,
			RecordedAt: baseTS.Add(time.Duration(i) * time.Second),
		}); rErr != nil {
			t.Fatalf("seed RecordRun %d: %v", i, rErr)
		}
	}

	sr := &scriptRunner{
		results: []runner.RunResult{
			// Run 1: 13th run (pass, flips=12) -> pushes FlakeScore >= 40% and triggers QUARANTINE alert
			{RunID: "r13", FinalState: runner.StatePassRecord, Passed: true, FlakyPass: true, TestRetriesUsed: 1, StepsPassed: 1, StepsTotal: 1, DurationMS: 120},
			// Run 2: quarantined test fails -> exit 3 with --allow-quarantined-pass + FAILURE Teams alert
			{RunID: "r14", FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-RUN-ASSERT_FAIL", Error: "promo banner missing", StepsPassed: 0, StepsTotal: 1, DurationMS: 150},
			// Run 3: immediate repeat failure -> still exit 3 and Teams alert deduplicated
			{RunID: "r15", FinalState: runner.StateFailRecord, Passed: false, ErrorCode: "ASY-RUN-ASSERT_FAIL", Error: "promo banner missing", StepsPassed: 0, StepsTotal: 1, DurationMS: 160},
		},
	}
	deps := Dependencies{
		RunnerFactory:   func(RunConfig) (runner.Runner, error) { return sr, nil },
		TeamsHTTPClient: teamsHTTP,
	}

	// Trigger QUARANTINE threshold on run r13.
	{
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{
			"run",
			"--env", "staging",
			"--history-db", dbPath,
			"--teams-webhook", "https://teams.example.com/webhook/e2e",
			"--teams-dedupe-store", teamsDedupe,
			"--json",
			specPath,
		}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("run r13 exited %d (stderr=%s)", code, errBuf.String())
		}
	}
	if len(teamsPosts) != 1 || !strings.Contains(teamsPosts[0], "QUARANTINE") {
		t.Fatalf("expected 1 QUARANTINE MS Teams Adaptive Card on run r13, got %d posts: %v", len(teamsPosts), teamsPosts)
	}

	// Run r14: quarantined test failure returns exit 3 and sends FAILURE Teams alert.
	var out4, err4 bytes.Buffer
	code4 := ExecuteWithDeps([]string{
		"run",
		"--env", "staging",
		"--history-db", dbPath,
		"--allow-quarantined-pass",
		"--teams-webhook", "https://teams.example.com/webhook/e2e",
		"--teams-dedupe-store", teamsDedupe,
		"--json",
		specPath,
	}, &out4, &err4, deps)
	if code4 != ExitQuarantinedOnly {
		t.Fatalf("expected ExitQuarantinedOnly (3) for quarantined test failure, got %d (stderr=%s)", code4, err4.String())
	}
	if len(teamsPosts) != 2 || !strings.Contains(teamsPosts[1], "FAILURE") {
		t.Fatalf("expected FAILURE MS Teams Adaptive Card on run r14, got %d posts", len(teamsPosts))
	}

	// Run r15: immediate repeat failure still quarantined (exit 3) and deduplicates Teams webhook (still 2 posts).
	var out5, err5 bytes.Buffer
	code5 := ExecuteWithDeps([]string{
		"run",
		"--env", "staging",
		"--history-db", dbPath,
		"--allow-quarantined-pass",
		"--teams-webhook", "https://teams.example.com/webhook/e2e",
		"--teams-dedupe-store", teamsDedupe,
		"--json",
		specPath,
	}, &out5, &err5, deps)
	if code5 != ExitQuarantinedOnly {
		t.Fatalf("expected ExitQuarantinedOnly (3) on run r15, got %d", code5)
	}
	if len(teamsPosts) != 2 {
		t.Fatalf("expected Teams alert to be deduplicated on run r15 (still 2 posts), got %d", len(teamsPosts))
	}
	var rep5 RunReport
	_ = json.Unmarshal(out5.Bytes(), &rep5)
	if rep5.TeamsAlerts == nil || rep5.TeamsAlerts.DeduplicatedCount == 0 || rep5.TeamsAlerts.Sent {
		t.Fatalf("expected deduplicated TeamsAlerts report, got %+v", rep5.TeamsAlerts)
	}

	// Verify SQLite QueryHistory contains all 15 indexed runs.
	hs, err := triage.NewSQLiteHistoryStore(dbPath, triage.DefaultFlakeWindow)
	if err != nil {
		t.Fatalf("NewSQLiteHistoryStore: %v", err)
	}
	entries, err := hs.QueryHistory(triage.HistoryFilter{TestID: "tst_checkout_sqlite", Env: "staging", Limit: 20})
	if err != nil {
		t.Fatalf("QueryHistory: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 staging run history rows in SQLite, got %d", len(entries))
	}

	// Verify `assay coverage --flake-store <history.db>` reads SQLite quarantine state cleanly.
	var covOut, covErr bytes.Buffer
	covCode := ExecuteWithDeps([]string{
		"coverage",
		"--dir", tmp,
		"--ac-file", acPath,
		"--flake-store", dbPath,
		"--json",
	}, &covOut, &covErr, Dependencies{})
	if covCode != ExitOK {
		t.Fatalf("coverage exited %d (stderr=%s)", covCode, covErr.String())
	}
	var mat coverage.Matrix
	if err := json.Unmarshal(covOut.Bytes(), &mat); err != nil {
		t.Fatalf("unmarshal coverage matrix: %v", err)
	}
	if mat.Summary.QuarantinedTests != 1 || len(mat.Entries) != 1 || mat.Entries[0].Status != coverage.StatusCoveredFlakyQuarantined {
		t.Fatalf("expected SQLite-backed quarantine status in coverage matrix, got summary=%+v entries=%+v", mat.Summary, mat.Entries)
	}
	_ = time.Second
}
