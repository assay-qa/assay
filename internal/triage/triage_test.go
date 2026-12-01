package triage

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/model"
)

func TestComputeFlakeScore(t *testing.T) {
	cases := []struct {
		name        string
		flips       int
		flakyPasses int
		window      int
		want        float64
	}{
		{
			name:        "healthy_zero_flips",
			flips:       0,
			flakyPasses: 0,
			window:      20,
			want:        0.0,
		},
		{
			name:        "single_run_window_returns_zero",
			flips:       1,
			flakyPasses: 1,
			window:      1,
			want:        0.0,
		},
		{
			name:        "quarantine_threshold_example",
			flips:       10,
			flakyPasses: 4,
			window:      20,
			want:        100.0 * (0.65*(10.0/19.0) + 0.35*(4.0/20.0)),
		},
		{
			name:        "maximum_saturated_flakiness",
			flips:       19,
			flakyPasses: 20,
			window:      20,
			want:        100.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeFlakeScore(tc.flips, tc.flakyPasses, tc.window)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("ComputeFlakeScore(%d, %d, %d) = %.12f, want %.12f",
					tc.flips, tc.flakyPasses, tc.window, got, tc.want)
			}
		})
	}
}

func TestClassifyFlakeStatus(t *testing.T) {
	if got := ClassifyFlakeStatus(5.0, 0); got != StatusHealthy {
		t.Fatalf("expected HEALTHY, got %s", got)
	}
	if got := ClassifyFlakeStatus(15.0, 1); got != StatusWatch {
		t.Fatalf("expected WATCH, got %s", got)
	}
	if got := ClassifyFlakeStatus(30.0, 1); got != StatusUnstable {
		t.Fatalf("expected UNSTABLE, got %s", got)
	}
	if got := ClassifyFlakeStatus(40.0, 0); got != StatusQuarantined {
		t.Fatalf("expected QUARANTINED at 40%%, got %s", got)
	}
	if got := ClassifyFlakeStatus(5.0, 3); got != StatusQuarantined {
		t.Fatalf("expected QUARANTINED at 3 consecutive flaky passes, got %s", got)
	}
}

func TestFileFlakeStoreRollingWindow(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "flakes.json")
	store := NewFileFlakeStore(storePath, 20)

	// 3 consecutive flaky passes -> quarantined even in early runs.
	for i := 1; i <= 3; i++ {
		rec, err := store.RecordRun(RunObservation{
			RunID:       "r_flaky",
			TestID:      "tst_flaky",
			Passed:      true,
			FlakyPass:   true,
			RetriesUsed: 1,
		})
		if err != nil {
			t.Fatalf("RecordRun %d: %v", i, err)
		}
		if i == 3 && (!rec.Quarantined || rec.Status != StatusQuarantined) {
			t.Fatalf("expected QUARANTINED after 3 consecutive flaky passes, got %+v", rec)
		}
	}

	quarantined, err := store.IsQuarantined("tst_flaky")
	if err != nil || !quarantined {
		t.Fatalf("expected IsQuarantined=true, got %v err=%v", quarantined, err)
	}

	// Verify trailing window trims cleanly at W=20.
	for i := 0; i < 25; i++ {
		_, err := store.RecordRun(RunObservation{
			RunID:  "r_stable",
			TestID: "tst_stable",
			Passed: true,
		})
		if err != nil {
			t.Fatalf("RecordRun stable %d: %v", i, err)
		}
	}
	rec, ok, err := store.GetRecord("tst_stable")
	if err != nil || !ok || rec.TotalRuns != 20 || rec.Status != StatusHealthy {
		t.Fatalf("expected capped 20 HEALTHY runs, got %+v ok=%v err=%v", rec, ok, err)
	}
}

type stubTriageProvider struct {
	content string
}

func (s *stubTriageProvider) Name() string { return "stub-model" }
func (s *stubTriageProvider) CompleteJSON(context.Context, model.RoleRequest) (model.ProviderResponse, error) {
	return model.ProviderResponse{
		Content:   s.content,
		TokensIn:  500,
		TokensOut: 80,
		Provider:  "stub-model",
		Model:     "m-triage",
	}, nil
}

func writeSampleEvidenceBundle(t *testing.T, dir string, harStatus int) {
	t.Helper()
	stepsDir := filepath.Join(dir, "steps", "step_3")
	if err := os.MkdirAll(stepsDir, 0o755); err != nil {
		t.Fatalf("mkdir steps: %v", err)
	}
	_ = os.WriteFile(filepath.Join(stepsDir, "snapshot-diff.txt"), []byte("- button \"Apply\"\n+ button \"Apply Discount\""), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "console.json"), []byte(`[{"level":"error","text":"Promo API failed with status 500"}]`), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "page-errors.json"), []byte(`[]`), 0o600)

	har, _ := json.Marshal(map[string]any{
		"log": map[string]any{
			"entries": []any{
				map[string]any{
					"request":  map[string]any{"method": "POST", "url": "http://127.0.0.1/api/v2/promo/preview"},
					"response": map[string]any{"status": harStatus},
				},
			},
		},
	})
	_ = os.WriteFile(filepath.Join(dir, "network.scrubbed.har"), har, 0o600)

	m := &evidence.Manifest{
		SchemaVersion:   evidence.SchemaVersionV1,
		RunID:           "run_42",
		TestID:          "tst_checkout",
		ScrubbedHARPath: "network.scrubbed.har",
		ConsolePath:     "console.json",
		PageErrorsPath:  "page-errors.json",
		RedactionSummary: evidence.RedactionSummary{
			HARHeadersScrubbedCount: 1,
			RedactionVerified:       true,
		},
		StepOffsets: []evidence.StepOffset{
			{StepID: "step_3", VideoOffsetMS: 1200, SnapshotDiffPath: "steps/step_3/snapshot-diff.txt"},
		},
	}
	if err := evidence.SaveManifest(filepath.Join(dir, "evidence.manifest.json"), m); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}
}

func TestTriagerRole05AndDeterministicFallback(t *testing.T) {
	bundleDir := t.TempDir()
	writeSampleEvidenceBundle(t, bundleDir, 200)

	t.Run("role_05_grounded_model_response", func(t *testing.T) {
		router := model.NewRoleRouter(model.RouterOptions{
			Providers: map[model.RoleID][]model.ModelProvider{
				model.RoleFailureTriager: {
					&stubTriageProvider{
						content: `{"category":"UI_DRIFT","confidence":0.94,"summary":"Button renamed to Apply Discount","citedEvidenceIds":["snap_diff#step_3"],"isExpectationBroken":false,"recommendedNextAction":"Propose LOCATOR_UPDATE"}`,
					},
				},
			},
			PricingByProvider: map[string]model.Pricing{"stub-model": {InputPer1M: 1.0, OutputPer1M: 2.0}},
			Budget:            model.BudgetConfig{MaxUSDPerRun: 1.0, MaxTriagePerRun: 1},
		})

		tr := NewTriager(router)
		out, err := tr.Triage(context.Background(), TriageRequest{
			BundleDir: bundleDir,
			ErrorCode: "ASY-RUN-LOCATOR",
			Origin:    "http://127.0.0.1/cart",
		})
		if err != nil {
			t.Fatalf("Triage error: %v", err)
		}
		if out.Source != "role-05" || out.Report.Category != CategoryUIDrift || out.CostUSD <= 0 {
			t.Fatalf("unexpected ROLE-05 outcome: %+v", out)
		}

		// Second call hits maxTriagePerRun=1 -> degrades gracefully to deterministic fallback.
		out2, err := tr.Triage(context.Background(), TriageRequest{
			BundleDir: bundleDir,
			ErrorCode: "ASY-RUN-LOCATOR",
			Origin:    "http://127.0.0.1/cart",
		})
		if err != nil {
			t.Fatalf("Triage fallback error: %v", err)
		}
		if out2.Source != "deterministic-fallback" || out2.Report.Category != CategoryUIDrift || out2.CostUSD != 0 {
			t.Fatalf("unexpected cost-cap fallback outcome: %+v", out2)
		}
	})

	t.Run("deterministic_fallback_rules", func(t *testing.T) {
		bugBundle := t.TempDir()
		writeSampleEvidenceBundle(t, bugBundle, 500)

		tr := NewTriager(nil)
		bugOut, err := tr.Triage(context.Background(), TriageRequest{BundleDir: bugBundle, ErrorCode: "ASY-ASSERT-FAIL"})
		if err != nil || bugOut.Report.Category != CategoryProductBug || !bugOut.Report.IsExpectationBroken || len(bugOut.Report.CitedEvidenceIDs) == 0 {
			t.Fatalf("expected PRODUCT_BUG for 500 HAR, got %+v err=%v", bugOut, err)
		}

		flakeOut, err := tr.Triage(context.Background(), TriageRequest{
			RunID:     "r1",
			TestID:    "t1",
			ErrorCode: "ASY-DRV-TIMEOUT",
			Context:   &BundleContext{RunID: "r1", TestID: "t1", ErrorCode: "ASY-DRV-TIMEOUT"},
		})
		if err != nil || flakeOut.Report.Category != CategoryFlake {
			t.Fatalf("expected FLAKE for timeout, got %+v err=%v", flakeOut, err)
		}

		envOut, err := tr.Triage(context.Background(), TriageRequest{
			RunID:     "r2",
			TestID:    "t2",
			ErrorCode: "ASY-DRV-POLICY",
			Context:   &BundleContext{RunID: "r2", TestID: "t2", ErrorCode: "ASY-DRV-POLICY"},
		})
		if err != nil || envOut.Report.Category != CategoryEnvData {
			t.Fatalf("expected ENV_DATA for policy error, got %+v err=%v", envOut, err)
		}
	})
}
