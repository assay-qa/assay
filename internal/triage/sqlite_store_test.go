package triage

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSQLiteHistoryStoreSchemaRollingWindowAndConcurrency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), ".assay", "history.db")
	storeAny, err := OpenFlakeStore(dbPath, DefaultFlakeWindow)
	if err != nil {
		t.Fatalf("OpenFlakeStore: %v", err)
	}
	store, ok := storeAny.(*SQLiteHistoryStore)
	if !ok {
		t.Fatalf("expected *SQLiteHistoryStore for .db path, got %T", storeAny)
	}

	rawHeader := make([]byte, 16)
	f, err := os.Open(dbPath)
	if err != nil {
		t.Fatalf("open db file: %v", err)
	}
	_, _ = f.Read(rawHeader)
	_ = f.Close()
	if !bytes.HasPrefix(rawHeader, []byte("SQLite format 3\x00")) {
		t.Fatalf("expected valid SQLite 3 database header, got %q", rawHeader)
	}

	// Verify expected tables and indexes exist in sqlite_master.
	type masterRow struct {
		Name string `json:"name"`
	}
	var objects []masterRow
	store.mu.Lock()
	qErr := store.queryJSONLocked(`SELECT name FROM sqlite_master WHERE type IN ('table','index') ORDER BY name;`, &objects)
	store.mu.Unlock()
	if qErr != nil {
		t.Fatalf("query sqlite_master: %v", qErr)
	}
	found := map[string]bool{}
	for _, o := range objects {
		found[o.Name] = true
	}
	for _, want := range []string{"runs", "flake_records", "idx_runs_test_recorded", "idx_runs_run_id", "idx_flake_quarantined"} {
		if !found[want] {
			t.Fatalf("expected sqlite object %q in sqlite_master, got %v", want, found)
		}
	}

	// Record 3 consecutive flaky passes -> must match FileFlakeStore quarantine policy.
	baseTime := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 3; i++ {
		rec, recErr := store.RecordRunHistory(RunHistoryEntry{
			RunID:       fmt.Sprintf("run_flaky_%d", i),
			TestID:      "tst_checkout_promo",
			SpecFile:    "tests/checkout.assay.json",
			Env:         "staging",
			Driver:      "web",
			FinalState:  "PASS_RECORD",
			Passed:      true,
			FlakyPass:   true,
			RetriesUsed: 1,
			DurationMS:  420,
			RecordedAt:  baseTime.Add(time.Duration(i) * time.Second),
		})
		if recErr != nil {
			t.Fatalf("RecordRunHistory %d: %v", i, recErr)
		}
		if i == 3 && (!rec.Quarantined || rec.Status != StatusQuarantined) {
			t.Fatalf("expected QUARANTINED after 3 consecutive flaky passes, got %+v", rec)
		}
	}

	// Verify QueryHistory filters work across indexed columns.
	if _, err := store.RecordRunHistory(RunHistoryEntry{
		RunID:      "run_prod_fail",
		TestID:     "tst_login",
		SpecFile:   "tests/login.assay.json",
		Env:        "production",
		Driver:     "web",
		FinalState: "FAIL_RECORD",
		Passed:     false,
		ErrorCode:  "ASY-RUN-ASSERT_FAIL",
		DurationMS: 900,
		RecordedAt: baseTime.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("RecordRunHistory fail: %v", err)
	}

	failedProd, err := store.QueryHistory(HistoryFilter{Env: "production", FailedOnly: true, Limit: 10})
	if err != nil {
		t.Fatalf("QueryHistory failed: %v", err)
	}
	if len(failedProd) != 1 || failedProd[0].TestID != "tst_login" || failedProd[0].RunID != "run_prod_fail" {
		t.Fatalf("unexpected filtered history: %+v", failedProd)
	}

	// Concurrent goroutine writes under -race.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, wErr := store.RecordRun(RunObservation{
				RunID:      fmt.Sprintf("conc_%d", idx),
				TestID:     fmt.Sprintf("tst_conc_%d", idx%2),
				Passed:     idx%2 == 0,
				RecordedAt: baseTime.Add(time.Duration(20+idx) * time.Second),
			})
			if wErr != nil {
				t.Errorf("concurrent RecordRun %d: %v", idx, wErr)
			}
		}(g)
	}
	wg.Wait()

	// Verify legacy JSON flake store migration into SQLite.
	jsonPath := filepath.Join(t.TempDir(), "flakes.json")
	jsonStore := NewFileFlakeStore(jsonPath, DefaultFlakeWindow)
	_, _ = jsonStore.RecordRun(RunObservation{RunID: "legacy_1", TestID: "tst_legacy", Passed: true, RecordedAt: baseTime})
	imported, err := store.ImportJSONFlakeStore(jsonPath)
	if err != nil || imported != 1 {
		t.Fatalf("ImportJSONFlakeStore imported=%d err=%v", imported, err)
	}
	gotLegacy, foundLegacy, err := store.GetRecord("tst_legacy")
	if err != nil || !foundLegacy || gotLegacy.TotalRuns != 1 {
		t.Fatalf("expected imported tst_legacy record, got found=%t rec=%+v err=%v", foundLegacy, gotLegacy, err)
	}
}
