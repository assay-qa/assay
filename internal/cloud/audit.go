package cloud

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
)

// GenesisAuditHash seeds sequence #1 in the append-only hash chain (SRS-027).
const GenesisAuditHash = "0000000000000000000000000000000000000000000000000000000000000000"

// AuditEvent captures the semantic payload recorded into the immutable audit stream.
type AuditEvent struct {
	TenantID     string         `json:"tenantId"`
	Actor        string         `json:"actor"`
	ActorRole    string         `json:"actorRole"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resourceType,omitempty"`
	ResourceID   string         `json:"resourceId,omitempty"`
	Outcome      string         `json:"outcome"` // "ALLOWED" | "DENIED" | "ERROR"
	ErrorCode    string         `json:"errorCode,omitempty"`
	Metadata     map[string]any `json:"metadata,omitempty"`
	RecordedAt   time.Time      `json:"recordedAt"`
}

// AuditEntry represents a hash-chained append-only audit log record (SRS-027).
type AuditEntry struct {
	Seq      uint64 `json:"seq"`
	PrevHash string `json:"prevHash"`
	Hash     string `json:"hash"`
	AuditEvent
}

// AuditVerificationReport summarizes full hash-chain integrity verification.
type AuditVerificationReport struct {
	Valid            bool   `json:"valid"`
	CheckedCount     int    `json:"checkedCount"`
	FirstTamperedSeq uint64 `json:"firstTamperedSeq,omitempty"`
	HeadSeq          uint64 `json:"headSeq"`
	HeadHash         string `json:"headHash"`
	Error            string `json:"error,omitempty"`
}

// AuditSink persists append-only hash-chained audit entries.
type AuditSink interface {
	Append(ctx context.Context, entry AuditEntry) error
	List(ctx context.Context, tenantID string) ([]AuditEntry, error)
	ListAll(ctx context.Context) ([]AuditEntry, error)
}

// MemoryAuditSink stores append-only audit entries in memory.
type MemoryAuditSink struct {
	mu      sync.RWMutex
	entries []AuditEntry
}

// NewMemoryAuditSink creates an empty in-memory audit sink.
func NewMemoryAuditSink() *MemoryAuditSink {
	return &MemoryAuditSink{}
}

// Append appends entry to the in-memory log.
func (s *MemoryAuditSink) Append(_ context.Context, entry AuditEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, cloneAuditEntry(entry))
	return nil
}

// List returns audit entries filtered by tenantID (or all if empty).
func (s *MemoryAuditSink) List(_ context.Context, tenantID string) ([]AuditEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tid := strings.TrimSpace(tenantID)
	out := make([]AuditEntry, 0, len(s.entries))
	for _, e := range s.entries {
		if tid != "" && e.TenantID != tid {
			continue
		}
		out = append(out, cloneAuditEntry(e))
	}
	return out, nil
}

// ListAll returns the complete sequential audit log for hash-chain verification.
func (s *MemoryAuditSink) ListAll(_ context.Context) ([]AuditEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AuditEntry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, cloneAuditEntry(e))
	}
	return out, nil
}

// FileAuditSink persists append-only NDJSON hash-chained entries to disk with fsync.
type FileAuditSink struct {
	mu   sync.Mutex
	path string
}

// NewFileAuditSink creates an append-only NDJSON audit log sink at path.
func NewFileAuditSink(path string) (*FileAuditSink, error) {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return nil, fmt.Errorf("audit log file path is required")
	}
	if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
		return nil, fmt.Errorf("create audit log dir: %w", err)
	}
	return &FileAuditSink{path: clean}, nil
}

// Append atomically appends one hash-chained JSON line and syncs to disk.
func (f *FileAuditSink) Append(_ context.Context, entry AuditEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	fh, err := os.OpenFile(f.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer fh.Close()
	if _, err := fh.Write(raw); err != nil {
		return err
	}
	return fh.Sync()
}

// List returns tenant-filtered audit entries parsed from the NDJSON file.
func (f *FileAuditSink) List(ctx context.Context, tenantID string) ([]AuditEntry, error) {
	all, err := f.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return all, nil
	}
	out := make([]AuditEntry, 0, len(all))
	for _, e := range all {
		if e.TenantID == tid {
			out = append(out, e)
		}
	}
	return out, nil
}

// ListAll parses all NDJSON audit entries from disk in sequence order.
func (f *FileAuditSink) ListAll(_ context.Context) ([]AuditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fh, err := os.Open(f.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer fh.Close()

	var out []AuditEntry
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, fmt.Errorf("parse audit entry line %d: %w", len(out)+1, err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// AuditLogger computes tamper-evident SHA-256 hash links and enforces SRS-027 fail-closed ASY-AUD-001 mode.
type AuditLogger struct {
	mu               sync.Mutex
	sink             AuditSink
	strictCompliance bool
	seq              uint64
	headHash         string
	nowFn            func() time.Time
}

// NewAuditLogger constructs an append-only hash-chained AuditLogger, resuming sequence/head if existing entries exist.
func NewAuditLogger(sink AuditSink, strictCompliance bool, nowFn func() time.Time) (*AuditLogger, error) {
	if sink == nil {
		sink = NewMemoryAuditSink()
	}
	l := &AuditLogger{
		sink:             sink,
		strictCompliance: strictCompliance,
		seq:              0,
		headHash:         GenesisAuditHash,
		nowFn:            nowFn,
	}
	existing, err := sink.ListAll(context.Background())
	if err == nil && len(existing) > 0 {
		last := existing[len(existing)-1]
		l.seq = last.Seq
		l.headHash = last.Hash
	}
	return l, nil
}

// StrictCompliance reports whether ASY-AUD-001 fail-closed enforcement is enabled.
func (l *AuditLogger) StrictCompliance() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.strictCompliance
}

// Record appends one hash-chained audit event; in strict compliance mode, sink failure rejects with ASY-AUD-001 (503).
func (l *AuditLogger) Record(ctx context.Context, ev AuditEvent) (AuditEntry, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if ev.RecordedAt.IsZero() {
		if l.nowFn != nil {
			ev.RecordedAt = l.nowFn().UTC()
		} else {
			ev.RecordedAt = time.Now().UTC()
		}
	} else {
		ev.RecordedAt = ev.RecordedAt.UTC()
	}
	if strings.TrimSpace(ev.Outcome) == "" {
		ev.Outcome = "ALLOWED"
	}

	nextSeq := l.seq + 1
	prev := l.headHash
	entry := AuditEntry{
		Seq:        nextSeq,
		PrevHash:   prev,
		AuditEvent: cloneAuditEvent(ev),
	}
	entry.Hash = computeAuditEntryHash(entry.Seq, entry.PrevHash, entry.AuditEvent)

	if err := l.sink.Append(ctx, entry); err != nil {
		if l.strictCompliance {
			return AuditEntry{}, &CloudError{
				Code:       ErrCodeAuditUnavailable,
				HTTPStatus: http.StatusServiceUnavailable,
				Message:    fmt.Sprintf("strict compliance mode: audit sink unreachable (%v)", err),
			}
		}
		return entry, err
	}

	l.seq = nextSeq
	l.headHash = entry.Hash
	return entry, nil
}

// ListTenant returns audit events visible to tenantID.
func (l *AuditLogger) ListTenant(ctx context.Context, tenantID string) ([]AuditEntry, error) {
	return l.sink.List(ctx, tenantID)
}

// Verify reads the complete hash chain from sink and verifies 100% of links and hashes.
func (l *AuditLogger) Verify(ctx context.Context) (AuditVerificationReport, error) {
	all, err := l.sink.ListAll(ctx)
	if err != nil {
		return AuditVerificationReport{
			Valid: false,
			Error: err.Error(),
		}, err
	}
	return VerifyAuditChain(all), nil
}

// VerifyAuditChain checks sequence continuity, PrevHash linkage, and recomputed SHA-256 digests across entries.
func VerifyAuditChain(entries []AuditEntry) AuditVerificationReport {
	if len(entries) == 0 {
		return AuditVerificationReport{
			Valid:        true,
			CheckedCount: 0,
			HeadSeq:      0,
			HeadHash:     GenesisAuditHash,
		}
	}
	expectedPrev := GenesisAuditHash
	var expectedSeq uint64 = 1
	for _, entry := range entries {
		if entry.Seq != expectedSeq {
			return AuditVerificationReport{
				Valid:            false,
				CheckedCount:     len(entries),
				FirstTamperedSeq: expectedSeq,
				HeadSeq:          entries[len(entries)-1].Seq,
				HeadHash:         entries[len(entries)-1].Hash,
				Error:            fmt.Sprintf("sequence gap at expected seq %d (got %d)", expectedSeq, entry.Seq),
			}
		}
		if entry.PrevHash != expectedPrev {
			return AuditVerificationReport{
				Valid:            false,
				CheckedCount:     len(entries),
				FirstTamperedSeq: entry.Seq,
				HeadSeq:          entries[len(entries)-1].Seq,
				HeadHash:         entries[len(entries)-1].Hash,
				Error:            fmt.Sprintf("prevHash mismatch at seq %d", entry.Seq),
			}
		}
		recomputed := computeAuditEntryHash(entry.Seq, entry.PrevHash, entry.AuditEvent)
		if entry.Hash != recomputed {
			return AuditVerificationReport{
				Valid:            false,
				CheckedCount:     len(entries),
				FirstTamperedSeq: entry.Seq,
				HeadSeq:          entries[len(entries)-1].Seq,
				HeadHash:         entries[len(entries)-1].Hash,
				Error:            fmt.Sprintf("hash tamper detected at seq %d", entry.Seq),
			}
		}
		expectedPrev = entry.Hash
		expectedSeq++
	}
	last := entries[len(entries)-1]
	return AuditVerificationReport{
		Valid:        true,
		CheckedCount: len(entries),
		HeadSeq:      last.Seq,
		HeadHash:     last.Hash,
	}
}

func computeAuditEntryHash(seq uint64, prevHash string, ev AuditEvent) string {
	type canonicalMetaKV struct {
		Key   string `json:"k"`
		Value any    `json:"v"`
	}
	var kvs []canonicalMetaKV
	if len(ev.Metadata) > 0 {
		keys := make([]string, 0, len(ev.Metadata))
		for k := range ev.Metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			kvs = append(kvs, canonicalMetaKV{Key: k, Value: ev.Metadata[k]})
		}
	}
	payload := struct {
		Seq          uint64            `json:"seq"`
		PrevHash     string            `json:"prevHash"`
		TenantID     string            `json:"tenantId"`
		Actor        string            `json:"actor"`
		ActorRole    string            `json:"actorRole"`
		Action       string            `json:"action"`
		ResourceType string            `json:"resourceType"`
		ResourceID   string            `json:"resourceId"`
		Outcome      string            `json:"outcome"`
		ErrorCode    string            `json:"errorCode"`
		Metadata     []canonicalMetaKV `json:"metadata,omitempty"`
		RecordedAt   string            `json:"recordedAt"`
	}{
		Seq:          seq,
		PrevHash:     prevHash,
		TenantID:     ev.TenantID,
		Actor:        ev.Actor,
		ActorRole:    ev.ActorRole,
		Action:       ev.Action,
		ResourceType: ev.ResourceType,
		ResourceID:   ev.ResourceID,
		Outcome:      ev.Outcome,
		ErrorCode:    ev.ErrorCode,
		Metadata:     kvs,
		RecordedAt:   ev.RecordedAt.UTC().Format(time.RFC3339Nano),
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func cloneAuditEvent(ev AuditEvent) AuditEvent {
	cp := ev
	scrubber := evidence.NewScrubber()
	if ev.Metadata != nil {
		cp.Metadata = make(map[string]any, len(ev.Metadata))
		for k, v := range ev.Metadata {
			if evidence.IsSensitiveFieldKey(k) {
				cp.Metadata[k] = "[REDACTED]"
				continue
			}
			if s, ok := v.(string); ok && s != "" {
				scrubbed, _ := scrubber.ScrubText(s)
				cp.Metadata[k] = scrubbed
				continue
			}
			cp.Metadata[k] = v
		}
	}
	return cp
}

func cloneAuditEntry(e AuditEntry) AuditEntry {
	cp := e
	cp.AuditEvent = cloneAuditEvent(e.AuditEvent)
	return cp
}
