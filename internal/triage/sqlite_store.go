package triage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RunHistoryEntry captures indexed execution telemetry and flake metadata for SQLite Topology 1 storage (TSD §8).
type RunHistoryEntry struct {
	RunID       string    `json:"runId"`
	TestID      string    `json:"testId"`
	SpecFile    string    `json:"specFile,omitempty"`
	Env         string    `json:"env,omitempty"`
	Driver      string    `json:"driver,omitempty"`
	FinalState  string    `json:"finalState,omitempty"`
	Passed      bool      `json:"passed"`
	FlakyPass   bool      `json:"flakyPass,omitempty"`
	RetriesUsed int       `json:"retriesUsed,omitempty"`
	LLMCalls    int       `json:"llmCalls,omitempty"`
	LLMCostUSD  float64   `json:"llmCostUsd,omitempty"`
	ErrorCode   string    `json:"errorCode,omitempty"`
	DurationMS  int64     `json:"durationMs,omitempty"`
	RecordedAt  time.Time `json:"recordedAt"`
}

// HistoryFilter narrows indexed run history queries against SQLiteHistoryStore.
type HistoryFilter struct {
	TestID     string
	RunID      string
	Env        string
	FailedOnly bool
	Limit      int
}

// SQLiteHistoryStore persists indexed run history and rolling FlakeRecords in a local SQLite WAL database (TSD §8).
type SQLiteHistoryStore struct {
	mu      sync.Mutex
	path    string
	binPath string
	window  int
}

// NewSQLiteHistoryStore initializes the SQLite WAL schema and indexes at dbPath.
func NewSQLiteHistoryStore(dbPath string, window int) (*SQLiteHistoryStore, error) {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" {
		return nil, fmt.Errorf("sqlite history db path must not be empty")
	}
	binPath, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil, fmt.Errorf("sqlite3 binary is required for SQLite history store %s: %w", trimmed, err)
	}
	if window <= 1 {
		window = DefaultFlakeWindow
	}
	dir := filepath.Dir(trimmed)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create sqlite history dir %s: %w", dir, err)
	}

	s := &SQLiteHistoryStore{
		path:    trimmed,
		binPath: binPath,
		window:  window,
	}
	if err := s.initSchema(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the filesystem path of the SQLite database.
func (s *SQLiteHistoryStore) Path() string {
	return s.path
}

func (s *SQLiteHistoryStore) initSchema() error {
	schemaSQL := `
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
PRAGMA busy_timeout=5000;

CREATE TABLE IF NOT EXISTS runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id TEXT NOT NULL,
  test_id TEXT NOT NULL,
  spec_file TEXT NOT NULL DEFAULT '',
  env TEXT NOT NULL DEFAULT '',
  driver TEXT NOT NULL DEFAULT '',
  final_state TEXT NOT NULL DEFAULT '',
  passed INTEGER NOT NULL,
  flaky_pass INTEGER NOT NULL DEFAULT 0,
  retries_used INTEGER NOT NULL DEFAULT 0,
  llm_calls INTEGER NOT NULL DEFAULT 0,
  llm_cost_usd REAL NOT NULL DEFAULT 0,
  error_code TEXT NOT NULL DEFAULT '',
  duration_ms INTEGER NOT NULL DEFAULT 0,
  recorded_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_runs_test_recorded ON runs(test_id, recorded_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_runs_run_id ON runs(run_id);

CREATE TABLE IF NOT EXISTS flake_records (
  test_id TEXT PRIMARY KEY,
  window_size INTEGER NOT NULL,
  total_runs INTEGER NOT NULL,
  flips INTEGER NOT NULL,
  flaky_passes INTEGER NOT NULL,
  consecutive_flaky_passes INTEGER NOT NULL,
  flake_score REAL NOT NULL,
  status TEXT NOT NULL,
  quarantined INTEGER NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_flake_quarantined ON flake_records(quarantined, flake_score DESC);
`
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execLocked(schemaSQL)
}

// RecordRun appends obs to the indexed runs table and updates the rolling FlakeRecord in SQLite.
func (s *SQLiteHistoryStore) RecordRun(obs RunObservation) (FlakeRecord, error) {
	return s.RecordRunHistory(RunHistoryEntry{
		RunID:       obs.RunID,
		TestID:      obs.TestID,
		Passed:      obs.Passed,
		FlakyPass:   obs.FlakyPass,
		RetriesUsed: obs.RetriesUsed,
		ErrorCode:   obs.ErrorCode,
		DurationMS:  obs.DurationMS,
		RecordedAt:  obs.RecordedAt,
	})
}

// RecordRunHistory persists full run telemetry and recomputes rolling flake score & quarantine state atomically.
func (s *SQLiteHistoryStore) RecordRunHistory(entry RunHistoryEntry) (FlakeRecord, error) {
	testID := strings.TrimSpace(entry.TestID)
	if testID == "" {
		return FlakeRecord{}, fmt.Errorf("testId must be non-empty")
	}
	if entry.RecordedAt.IsZero() {
		entry.RecordedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	insertSQL := fmt.Sprintf(`
BEGIN IMMEDIATE;
INSERT INTO runs (
  run_id, test_id, spec_file, env, driver, final_state,
  passed, flaky_pass, retries_used, llm_calls, llm_cost_usd,
  error_code, duration_ms, recorded_at
) VALUES (
  %s, %s, %s, %s, %s, %s,
  %d, %d, %d, %d, %s,
  %s, %d, %s
);
COMMIT;
`,
		sqlQuote(entry.RunID),
		sqlQuote(testID),
		sqlQuote(entry.SpecFile),
		sqlQuote(entry.Env),
		sqlQuote(entry.Driver),
		sqlQuote(entry.FinalState),
		boolToInt(entry.Passed),
		boolToInt(entry.FlakyPass),
		entry.RetriesUsed,
		entry.LLMCalls,
		strconv.FormatFloat(entry.LLMCostUSD, 'f', 6, 64),
		sqlQuote(entry.ErrorCode),
		entry.DurationMS,
		sqlQuote(entry.RecordedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := s.execLocked(insertSQL); err != nil {
		return FlakeRecord{}, fmt.Errorf("insert sqlite run history: %w", err)
	}

	history, err := s.loadTrailingObservationsLocked(testID)
	if err != nil {
		return FlakeRecord{}, err
	}

	rec := computeFlakeRecord(testID, history, s.window, now)
	upsertSQL := fmt.Sprintf(`
BEGIN IMMEDIATE;
INSERT INTO flake_records (
  test_id, window_size, total_runs, flips, flaky_passes,
  consecutive_flaky_passes, flake_score, status, quarantined, updated_at
) VALUES (
  %s, %d, %d, %d, %d,
  %d, %s, %s, %d, %s
)
ON CONFLICT(test_id) DO UPDATE SET
  window_size = excluded.window_size,
  total_runs = excluded.total_runs,
  flips = excluded.flips,
  flaky_passes = excluded.flaky_passes,
  consecutive_flaky_passes = excluded.consecutive_flaky_passes,
  flake_score = excluded.flake_score,
  status = excluded.status,
  quarantined = excluded.quarantined,
  updated_at = excluded.updated_at;
COMMIT;
`,
		sqlQuote(rec.TestID),
		rec.WindowSize,
		rec.TotalRuns,
		rec.Flips,
		rec.FlakyPasses,
		rec.ConsecutiveFlakyPasses,
		strconv.FormatFloat(rec.FlakeScore, 'f', 4, 64),
		sqlQuote(string(rec.Status)),
		boolToInt(rec.Quarantined),
		sqlQuote(rec.UpdatedAt.UTC().Format(time.RFC3339Nano)),
	)
	if err := s.execLocked(upsertSQL); err != nil {
		return FlakeRecord{}, fmt.Errorf("upsert sqlite flake record: %w", err)
	}
	return rec, nil
}

// GetRecord loads the stored FlakeRecord and trailing observations for testID from SQLite.
func (s *SQLiteHistoryStore) GetRecord(testID string) (FlakeRecord, bool, error) {
	trimmed := strings.TrimSpace(testID)
	if trimmed == "" {
		return FlakeRecord{}, false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	type row struct {
		TestID                 string  `json:"test_id"`
		WindowSize             int     `json:"window_size"`
		TotalRuns              int     `json:"total_runs"`
		Flips                  int     `json:"flips"`
		FlakyPasses            int     `json:"flaky_passes"`
		ConsecutiveFlakyPasses int     `json:"consecutive_flaky_passes"`
		FlakeScore             float64 `json:"flake_score"`
		Status                 string  `json:"status"`
		Quarantined            int     `json:"quarantined"`
		UpdatedAt              string  `json:"updated_at"`
	}
	q := fmt.Sprintf(`SELECT test_id, window_size, total_runs, flips, flaky_passes, consecutive_flaky_passes, flake_score, status, quarantined, updated_at FROM flake_records WHERE test_id = %s LIMIT 1;`, sqlQuote(trimmed))
	var rows []row
	if err := s.queryJSONLocked(q, &rows); err != nil {
		return FlakeRecord{}, false, err
	}
	if len(rows) == 0 {
		return FlakeRecord{}, false, nil
	}
	history, err := s.loadTrailingObservationsLocked(trimmed)
	if err != nil {
		return FlakeRecord{}, false, err
	}

	r := rows[0]
	updated, _ := time.Parse(time.RFC3339Nano, r.UpdatedAt)
	return FlakeRecord{
		TestID:                 r.TestID,
		WindowSize:             r.WindowSize,
		TotalRuns:              r.TotalRuns,
		Flips:                  r.Flips,
		FlakyPasses:            r.FlakyPasses,
		ConsecutiveFlakyPasses: r.ConsecutiveFlakyPasses,
		FlakeScore:             r.FlakeScore,
		Status:                 FlakeStatus(r.Status),
		Quarantined:            r.Quarantined != 0,
		UpdatedAt:              updated,
		History:                history,
	}, true, nil
}

// IsQuarantined reports whether testID is marked quarantined in flake_records.
func (s *SQLiteHistoryStore) IsQuarantined(testID string) (bool, error) {
	trimmed := strings.TrimSpace(testID)
	if trimmed == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	type row struct {
		Quarantined int `json:"quarantined"`
	}
	var rows []row
	q := fmt.Sprintf(`SELECT quarantined FROM flake_records WHERE test_id = %s LIMIT 1;`, sqlQuote(trimmed))
	if err := s.queryJSONLocked(q, &rows); err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	return rows[0].Quarantined != 0, nil
}

// ListRecords returns all stored FlakeRecords sorted deterministically by TestID.
func (s *SQLiteHistoryStore) ListRecords() ([]FlakeRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	type row struct {
		TestID                 string  `json:"test_id"`
		WindowSize             int     `json:"window_size"`
		TotalRuns              int     `json:"total_runs"`
		Flips                  int     `json:"flips"`
		FlakyPasses            int     `json:"flaky_passes"`
		ConsecutiveFlakyPasses int     `json:"consecutive_flaky_passes"`
		FlakeScore             float64 `json:"flake_score"`
		Status                 string  `json:"status"`
		Quarantined            int     `json:"quarantined"`
		UpdatedAt              string  `json:"updated_at"`
	}
	var rows []row
	q := `SELECT test_id, window_size, total_runs, flips, flaky_passes, consecutive_flaky_passes, flake_score, status, quarantined, updated_at FROM flake_records ORDER BY test_id ASC;`
	if err := s.queryJSONLocked(q, &rows); err != nil {
		return nil, err
	}
	out := make([]FlakeRecord, 0, len(rows))
	for _, r := range rows {
		history, err := s.loadTrailingObservationsLocked(r.TestID)
		if err != nil {
			return nil, err
		}
		updated, _ := time.Parse(time.RFC3339Nano, r.UpdatedAt)
		out = append(out, FlakeRecord{
			TestID:                 r.TestID,
			WindowSize:             r.WindowSize,
			TotalRuns:              r.TotalRuns,
			Flips:                  r.Flips,
			FlakyPasses:            r.FlakyPasses,
			ConsecutiveFlakyPasses: r.ConsecutiveFlakyPasses,
			FlakeScore:             r.FlakeScore,
			Status:                 FlakeStatus(r.Status),
			Quarantined:            r.Quarantined != 0,
			UpdatedAt:              updated,
			History:                history,
		})
	}
	return out, nil
}

// QueryHistory returns indexed run history records filtered by filter (ordered newest first).
func (s *SQLiteHistoryStore) QueryHistory(filter HistoryFilter) ([]RunHistoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var where []string
	if v := strings.TrimSpace(filter.TestID); v != "" {
		where = append(where, "test_id = "+sqlQuote(v))
	}
	if v := strings.TrimSpace(filter.RunID); v != "" {
		where = append(where, "run_id = "+sqlQuote(v))
	}
	if v := strings.TrimSpace(filter.Env); v != "" {
		where = append(where, "env = "+sqlQuote(v))
	}
	if filter.FailedOnly {
		where = append(where, "passed = 0")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}

	var b strings.Builder
	b.WriteString(`SELECT run_id, test_id, spec_file, env, driver, final_state, passed, flaky_pass, retries_used, llm_calls, llm_cost_usd, error_code, duration_ms, recorded_at FROM runs`)
	if len(where) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(where, " AND "))
	}
	b.WriteString(fmt.Sprintf(" ORDER BY recorded_at DESC, id DESC LIMIT %d;", limit))

	type row struct {
		RunID       string  `json:"run_id"`
		TestID      string  `json:"test_id"`
		SpecFile    string  `json:"spec_file"`
		Env         string  `json:"env"`
		Driver      string  `json:"driver"`
		FinalState  string  `json:"final_state"`
		Passed      int     `json:"passed"`
		FlakyPass   int     `json:"flaky_pass"`
		RetriesUsed int     `json:"retries_used"`
		LLMCalls    int     `json:"llm_calls"`
		LLMCostUSD  float64 `json:"llm_cost_usd"`
		ErrorCode   string  `json:"error_code"`
		DurationMS  int64   `json:"duration_ms"`
		RecordedAt  string  `json:"recorded_at"`
	}
	var rows []row
	if err := s.queryJSONLocked(b.String(), &rows); err != nil {
		return nil, err
	}

	out := make([]RunHistoryEntry, 0, len(rows))
	for _, r := range rows {
		ts, _ := time.Parse(time.RFC3339Nano, r.RecordedAt)
		out = append(out, RunHistoryEntry{
			RunID:       r.RunID,
			TestID:      r.TestID,
			SpecFile:    r.SpecFile,
			Env:         r.Env,
			Driver:      r.Driver,
			FinalState:  r.FinalState,
			Passed:      r.Passed != 0,
			FlakyPass:   r.FlakyPass != 0,
			RetriesUsed: r.RetriesUsed,
			LLMCalls:    r.LLMCalls,
			LLMCostUSD:  r.LLMCostUSD,
			ErrorCode:   r.ErrorCode,
			DurationMS:  r.DurationMS,
			RecordedAt:  ts,
		})
	}
	return out, nil
}

// ImportJSONFlakeStore migrates existing JSON FileFlakeStore history records into this SQLite store.
func (s *SQLiteHistoryStore) ImportJSONFlakeStore(jsonPath string) (int, error) {
	fileStore := NewFileFlakeStore(jsonPath, s.window)
	recs, err := fileStore.ListRecords()
	if err != nil {
		return 0, err
	}
	imported := 0
	for _, rec := range recs {
		for _, obs := range rec.History {
			if _, recErr := s.RecordRun(obs); recErr != nil {
				return imported, recErr
			}
			imported++
		}
	}
	return imported, nil
}

func (s *SQLiteHistoryStore) loadTrailingObservationsLocked(testID string) ([]RunObservation, error) {
	type obsRow struct {
		RunID       string `json:"run_id"`
		TestID      string `json:"test_id"`
		Passed      int    `json:"passed"`
		FlakyPass   int    `json:"flaky_pass"`
		RetriesUsed int    `json:"retries_used"`
		ErrorCode   string `json:"error_code"`
		DurationMS  int64  `json:"duration_ms"`
		RecordedAt  string `json:"recorded_at"`
	}
	q := fmt.Sprintf(`SELECT run_id, test_id, passed, flaky_pass, retries_used, error_code, duration_ms, recorded_at FROM runs WHERE test_id = %s ORDER BY recorded_at DESC, id DESC LIMIT %d;`,
		sqlQuote(testID), s.window)
	var rows []obsRow
	if err := s.queryJSONLocked(q, &rows); err != nil {
		return nil, err
	}
	out := make([]RunObservation, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		r := rows[i]
		ts, _ := time.Parse(time.RFC3339Nano, r.RecordedAt)
		out = append(out, RunObservation{
			RunID:       r.RunID,
			TestID:      r.TestID,
			Passed:      r.Passed != 0,
			FlakyPass:   r.FlakyPass != 0,
			RetriesUsed: r.RetriesUsed,
			ErrorCode:   r.ErrorCode,
			DurationMS:  r.DurationMS,
			RecordedAt:  ts,
		})
	}
	return out, nil
}

func (s *SQLiteHistoryStore) execLocked(sqlScript string) error {
	cmd := exec.Command(s.binPath, "-batch", "-bail", "-cmd", ".timeout 5000", s.path)
	cmd.Stdin = strings.NewReader(sqlScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sqlite3 exec failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (s *SQLiteHistoryStore) queryJSONLocked(querySQL string, dst any) error {
	cmd := exec.Command(s.binPath, "-batch", "-bail", "-cmd", ".timeout 5000", "-json", s.path)
	cmd.Stdin = strings.NewReader(querySQL)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sqlite3 query failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	trimmed := bytes.TrimSpace(stdout.Bytes())
	if len(trimmed) == 0 {
		return nil
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("decode sqlite3 JSON output: %w (raw=%s)", err, string(trimmed))
	}
	return nil
}

func sqlQuote(s string) string {
	clean := strings.ReplaceAll(s, "\x00", "")
	clean = strings.ReplaceAll(clean, "'", "''")
	return "'" + clean + "'"
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
