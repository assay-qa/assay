package cloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/integrations"
)

const (
	SyncStatusQueued     = "QUEUED"
	SyncStatusRetrying   = "RETRYING"
	SyncStatusSucceeded  = "SUCCEEDED"
	SyncStatusDeadLetter = "DEAD_LETTER"
)

// VerifyWebhookHMAC validates an incoming Jira/Linear webhook SHA-256 signature.
func VerifyWebhookHMAC(secret, headerSig string, body []byte) bool {
	if strings.TrimSpace(secret) == "" {
		return true
	}
	sigHex := strings.TrimSpace(headerSig)
	sigHex = strings.TrimPrefix(sigHex, "sha256=")
	gotBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	wantBytes := mac.Sum(nil)
	return hmac.Equal(gotBytes, wantBytes)
}

// ParseJiraWebhookACs extracts ACCEPTANCE_CRITERION records from a Jira issue webhook payload (SRS-021).
func ParseJiraWebhookACs(tenantID string, payload []byte) ([]AcceptanceCriterionRecord, error) {
	var raw struct {
		SuiteID string `json:"suiteId,omitempty"`
		Issue   struct {
			Key    string `json:"key"`
			Fields struct {
				Summary     string `json:"summary"`
				Description string `json:"description"`
			} `json:"fields"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invalid Jira webhook JSON: " + err.Error()}
	}
	key := strings.TrimSpace(raw.Issue.Key)
	if key == "" {
		return nil, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "Jira webhook missing issue.key"}
	}
	return buildTrackerACs(tenantID, raw.SuiteID, "jira:"+key, key, raw.Issue.Fields.Summary, raw.Issue.Fields.Description), nil
}

// ParseLinearWebhookACs extracts ACCEPTANCE_CRITERION records from a Linear issue webhook payload (SRS-021).
func ParseLinearWebhookACs(tenantID string, payload []byte) ([]AcceptanceCriterionRecord, error) {
	var raw struct {
		SuiteID string `json:"suiteId,omitempty"`
		Data    struct {
			Identifier  string `json:"identifier"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invalid Linear webhook JSON: " + err.Error()}
	}
	ident := strings.TrimSpace(raw.Data.Identifier)
	if ident == "" {
		return nil, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "Linear webhook missing data.identifier"}
	}
	return buildTrackerACs(tenantID, raw.SuiteID, "linear:"+ident, ident, raw.Data.Title, raw.Data.Description), nil
}

func buildTrackerACs(tenantID, suiteID, sourceRef, storyKey, summary, description string) []AcceptanceCriterionRecord {
	now := time.Now().UTC()
	var out []AcceptanceCriterionRecord
	idx := 0
	for _, line := range strings.Split(description, "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimLeft(trimmed, "-* ")
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(trimmed), "AC-") || strings.Contains(trimmed, "#AC-") {
			idx++
			acID := fmt.Sprintf("%s#AC-%d", storyKey, idx)
			title := trimmed
			if colon := strings.IndexByte(trimmed, ':'); colon > 0 && colon < 24 {
				prefix := strings.TrimSpace(trimmed[:colon])
				if strings.HasPrefix(strings.ToUpper(prefix), "AC-") {
					acID = storyKey + "#" + strings.ToUpper(prefix)
				}
				if rest := strings.TrimSpace(trimmed[colon+1:]); rest != "" {
					title = rest
				}
			}
			out = append(out, AcceptanceCriterionRecord{
				TenantID:  tenantID,
				ACID:      acID,
				SuiteID:   suiteID,
				Title:     title,
				SourceRef: sourceRef,
				Status:    "UNCOVERED",
				UpdatedAt: now,
			})
		}
	}
	if len(out) == 0 {
		out = append(out, AcceptanceCriterionRecord{
			TenantID:  tenantID,
			ACID:      storyKey + "#AC-1",
			SuiteID:   suiteID,
			Title:     strings.TrimSpace(summary),
			SourceRef: sourceRef,
			Status:    "UNCOVERED",
			UpdatedAt: now,
		})
	}
	return out
}

// CoveragePushJob tracks an asynchronous outbound Jira/Linear coverage sync with exponential backoff retries (SRS-021).
type CoveragePushJob struct {
	JobID       string          `json:"jobId"`
	TenantID    string          `json:"tenantId"`
	Provider    string          `json:"provider"`
	Matrix      coverage.Matrix `json:"matrix"`
	Status      string          `json:"status"`
	Attempts    int             `json:"attempts"`
	MaxRetries  int             `json:"maxRetries"`
	NextRetryAt time.Time       `json:"nextRetryAt"`
	LastError   string          `json:"lastError,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

// CoveragePushFunc delivers one queued CoveragePushJob to an external issue tracker.
type CoveragePushFunc func(ctx context.Context, job CoveragePushJob) error

// CoverageSyncQueue retries outbound Jira/Linear coverage pushes asynchronously without ever failing CI runs.
type CoverageSyncQueue struct {
	mu          sync.Mutex
	jobs        map[string]*CoveragePushJob
	order       []string
	pushFn      CoveragePushFunc
	baseBackoff time.Duration
	maxRetries  int
	nowFn       func() time.Time
	seq         int64
}

// NewCoverageSyncQueue creates an asynchronous CoverageSyncQueue with exponential backoff defaults.
func NewCoverageSyncQueue(pushFn CoveragePushFunc, baseBackoff time.Duration, maxRetries int, nowFn func() time.Time) *CoverageSyncQueue {
	if baseBackoff <= 0 {
		baseBackoff = 15 * time.Second
	}
	if maxRetries <= 0 {
		maxRetries = 4
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if pushFn == nil {
		pushFn = func(ctx context.Context, job CoveragePushJob) error {
			cfg := integrations.LoadTrackerConfigFromEnv()
			rep := integrations.PushCoverageToTracker(ctx, job.Matrix, job.Provider, cfg, nil)
			if rep.Failed > 0 {
				return fmt.Errorf("coverage push had %d tracker failure(s)", rep.Failed)
			}
			return nil
		}
	}
	return &CoverageSyncQueue{
		jobs:        make(map[string]*CoveragePushJob),
		pushFn:      pushFn,
		baseBackoff: baseBackoff,
		maxRetries:  maxRetries,
		nowFn:       nowFn,
	}
}

// Enqueue queues an outbound coverage push immediately without blocking or failing CI.
func (q *CoverageSyncQueue) Enqueue(tenantID, provider string, matrix coverage.Matrix) CoveragePushJob {
	now := q.nowFn().UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.seq++
	id := fmt.Sprintf("sync_%d_%s", q.seq, randomHex(4))
	job := &CoveragePushJob{
		JobID:       id,
		TenantID:    tenantID,
		Provider:    strings.ToLower(strings.TrimSpace(provider)),
		Matrix:      matrix,
		Status:      SyncStatusQueued,
		Attempts:    0,
		MaxRetries:  q.maxRetries,
		NextRetryAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	q.jobs[id] = job
	q.order = append(q.order, id)
	return *job
}

// ProcessDue executes due jobs and reschedules transient tracker outages with exponential backoff.
func (q *CoverageSyncQueue) ProcessDue(ctx context.Context, now time.Time) int {
	if now.IsZero() {
		now = q.nowFn().UTC()
	}
	q.mu.Lock()
	var due []*CoveragePushJob
	for _, id := range q.order {
		job := q.jobs[id]
		if job == nil {
			continue
		}
		if (job.Status == SyncStatusQueued || job.Status == SyncStatusRetrying) && !job.NextRetryAt.After(now) {
			cp := *job
			due = append(due, &cp)
		}
	}
	q.mu.Unlock()

	processed := 0
	for _, candidate := range due {
		err := q.pushFn(ctx, *candidate)
		processed++

		q.mu.Lock()
		live := q.jobs[candidate.JobID]
		if live != nil {
			live.Attempts++
			live.UpdatedAt = now.UTC()
			if err == nil {
				live.Status = SyncStatusSucceeded
				live.LastError = ""
			} else {
				live.LastError = err.Error()
				if live.Attempts >= live.MaxRetries {
					live.Status = SyncStatusDeadLetter
				} else {
					live.Status = SyncStatusRetrying
					shift := live.Attempts - 1
					if shift < 0 {
						shift = 0
					}
					backoff := q.baseBackoff * (1 << shift)
					live.NextRetryAt = now.UTC().Add(backoff)
				}
			}
		}
		q.mu.Unlock()
	}
	return processed
}

// ListJobs returns queued/retrying/completed coverage push jobs scoped to tenantID.
func (q *CoverageSyncQueue) ListJobs(tenantID string) []CoveragePushJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []CoveragePushJob
	for _, id := range q.order {
		job := q.jobs[id]
		if job != nil && job.TenantID == tenantID {
			out = append(out, *job)
		}
	}
	return out
}
