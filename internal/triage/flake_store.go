package triage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// FlakeStore abstracts rolling flake history persistence (JSON file or indexed SQLite store).
type FlakeStore interface {
	RecordRun(obs RunObservation) (FlakeRecord, error)
	GetRecord(testID string) (FlakeRecord, bool, error)
	IsQuarantined(testID string) (bool, error)
	ListRecords() ([]FlakeRecord, error)
}

// IsSQLiteStorePath returns true when path uses a SQLite database file extension (.db, .sqlite, .sqlite3).
func IsSQLiteStorePath(path string) bool {
	ext := strings.ToLower(strings.TrimSpace(filepath.Ext(path)))
	return ext == ".db" || ext == ".sqlite" || ext == ".sqlite3"
}

// OpenFlakeStore opens either a SQLiteHistoryStore (.db/.sqlite/.sqlite3) or FileFlakeStore (.json).
func OpenFlakeStore(path string, window int) (FlakeStore, error) {
	if IsSQLiteStorePath(path) {
		return NewSQLiteHistoryStore(path, window)
	}
	return NewFileFlakeStore(path, window), nil
}

// RunObservation records one completed (non-aborted) execution for rolling flake scoring.
type RunObservation struct {
	RunID       string    `json:"runId"`
	TestID      string    `json:"testId"`
	Passed      bool      `json:"passed"`
	FlakyPass   bool      `json:"flakyPass,omitempty"`
	RetriesUsed int       `json:"retriesUsed,omitempty"`
	ErrorCode   string    `json:"errorCode,omitempty"`
	DurationMS  int64     `json:"durationMs,omitempty"`
	RecordedAt  time.Time `json:"recordedAt"`
}

// FlakeRecord holds the rolling W-run flake history and computed quarantine status for one test.
type FlakeRecord struct {
	TestID                 string           `json:"testId"`
	WindowSize             int              `json:"windowSize"`
	TotalRuns              int              `json:"totalRuns"`
	Flips                  int              `json:"flips"`
	FlakyPasses            int              `json:"flakyPasses"`
	ConsecutiveFlakyPasses int              `json:"consecutiveFlakyPasses"`
	FlakeScore             float64          `json:"flakeScore"`
	Status                 FlakeStatus      `json:"status"`
	Quarantined            bool             `json:"quarantined"`
	UpdatedAt              time.Time        `json:"updatedAt"`
	History                []RunObservation `json:"history"`
}

// FileFlakeStore persists rolling FlakeRecords in a local JSON file with atomic writes.
type FileFlakeStore struct {
	mu     sync.Mutex
	path   string
	window int
}

// NewFileFlakeStore creates a FileFlakeStore backed by path using trailing window W (default 20).
func NewFileFlakeStore(path string, window int) *FileFlakeStore {
	if window <= 1 {
		window = DefaultFlakeWindow
	}
	return &FileFlakeStore{
		path:   path,
		window: window,
	}
}

// RecordRun appends obs to testID's trailing window, recomputes FlakeScore & Status, and persists atomically.
func (s *FileFlakeStore) RecordRun(obs RunObservation) (FlakeRecord, error) {
	if obs.TestID == "" {
		return FlakeRecord{}, fmt.Errorf("testId must be non-empty")
	}
	if obs.RecordedAt.IsZero() {
		obs.RecordedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	records, err := s.loadLocked()
	if err != nil {
		return FlakeRecord{}, err
	}

	rec := records[obs.TestID]
	rec.TestID = obs.TestID
	rec.WindowSize = s.window
	rec.History = append(rec.History, obs)
	if len(rec.History) > s.window {
		rec.History = rec.History[len(rec.History)-s.window:]
	}

	flips := 0
	flakyPasses := 0
	for i, item := range rec.History {
		if i > 0 && item.Passed != rec.History[i-1].Passed {
			flips++
		}
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			flakyPasses++
		}
	}

	consecutiveFlaky := 0
	for i := len(rec.History) - 1; i >= 0; i-- {
		item := rec.History[i]
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			consecutiveFlaky++
		} else {
			break
		}
	}

	score := ComputeFlakeScore(flips, flakyPasses, s.window)
	status := ClassifyFlakeStatus(score, consecutiveFlaky)

	rec.TotalRuns = len(rec.History)
	rec.Flips = flips
	rec.FlakyPasses = flakyPasses
	rec.ConsecutiveFlakyPasses = consecutiveFlaky
	rec.FlakeScore = score
	rec.Status = status
	rec.Quarantined = status == StatusQuarantined
	rec.UpdatedAt = time.Now().UTC()

	records[obs.TestID] = rec
	if err := s.saveLocked(records); err != nil {
		return FlakeRecord{}, err
	}
	return rec, nil
}

func computeFlakeRecord(testID string, history []RunObservation, window int, now time.Time) FlakeRecord {
	if window <= 1 {
		window = DefaultFlakeWindow
	}
	if len(history) > window {
		history = history[len(history)-window:]
	} else {
		copied := make([]RunObservation, len(history))
		copy(copied, history)
		history = copied
	}

	flips := 0
	flakyPasses := 0
	for i, item := range history {
		if i > 0 && item.Passed != history[i-1].Passed {
			flips++
		}
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			flakyPasses++
		}
	}

	consecutiveFlaky := 0
	for i := len(history) - 1; i >= 0; i-- {
		item := history[i]
		if item.Passed && (item.FlakyPass || item.RetriesUsed > 0) {
			consecutiveFlaky++
		} else {
			break
		}
	}

	score := ComputeFlakeScore(flips, flakyPasses, window)
	status := ClassifyFlakeStatus(score, consecutiveFlaky)

	return FlakeRecord{
		TestID:                 testID,
		WindowSize:             window,
		TotalRuns:              len(history),
		Flips:                  flips,
		FlakyPasses:            flakyPasses,
		ConsecutiveFlakyPasses: consecutiveFlaky,
		FlakeScore:             score,
		Status:                 status,
		Quarantined:            status == StatusQuarantined,
		UpdatedAt:              now.UTC(),
		History:                history,
	}
}

// GetRecord returns the stored FlakeRecord for testID, if any.
func (s *FileFlakeStore) GetRecord(testID string) (FlakeRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.loadLocked()
	if err != nil {
		return FlakeRecord{}, false, err
	}
	rec, ok := records[testID]
	return rec, ok, nil
}

// IsQuarantined reports whether testID is currently marked QUARANTINED.
func (s *FileFlakeStore) IsQuarantined(testID string) (bool, error) {
	rec, ok, err := s.GetRecord(testID)
	if err != nil || !ok {
		return false, err
	}
	return rec.Quarantined, nil
}

// ListRecords returns all stored FlakeRecord entries sorted deterministically by TestID.
func (s *FileFlakeStore) ListRecords() ([]FlakeRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	records, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(records))
	for k := range records {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]FlakeRecord, 0, len(keys))
	for _, k := range keys {
		out = append(out, records[k])
	}
	return out, nil
}

func (s *FileFlakeStore) loadLocked() (map[string]FlakeRecord, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]FlakeRecord), nil
		}
		return nil, fmt.Errorf("read flake store %s: %w", s.path, err)
	}
	if len(data) == 0 {
		return make(map[string]FlakeRecord), nil
	}
	var records map[string]FlakeRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("parse flake store %s: %w", s.path, err)
	}
	if records == nil {
		records = make(map[string]FlakeRecord)
	}
	return records, nil
}

func (s *FileFlakeStore) saveLocked(records map[string]FlakeRecord) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create flake store dir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal flake store: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".flake-*")
	if err != nil {
		return fmt.Errorf("create temp flake store: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
