package cloud

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultHeartbeatTimeout defines the worker lease expiry window before shard reassignment (SRS-023).
	DefaultHeartbeatTimeout = 30 * time.Second
	// UNV02MaxSessionsPer4vCPU8GB caps concurrent browser/desktop sessions per 4-vCPU/8 GB node (UNV-02).
	UNV02MaxSessionsPer4vCPU8GB = 4

	ErrCodeStaleLease       = "ASY-CLOUD-STALE_LEASE"
	ErrCodeCapacityExceeded = "ASY-CLOUD-CAPACITY"

	ShardStatusQueued    = "QUEUED"
	ShardStatusLeased    = "LEASED"
	ShardStatusCompleted = "COMPLETED"
	ShardStatusFailed    = "FAILED"

	WorkerStatusOnline   = "ONLINE"
	WorkerStatusStale    = "STALE"
	WorkerStatusDraining = "DRAINING"
)

// SchedulerConfig configures lease expiry, default shard retries, and session storage isolation.
type SchedulerConfig struct {
	HeartbeatTimeout time.Duration
	DefaultMaxAttempts int
	SessionRoot      string
	NowFn            func() time.Time
}

// WorkerRegistrationRequest registers a Linux web pod or macOS/Windows desktop pool node.
type WorkerRegistrationRequest struct {
	WorkerID       string   `json:"workerId"`
	TenantID       string   `json:"tenantId,omitempty"` // empty => shared multi-tenant pool; non-empty => dedicated tenant runner
	Pool           string   `json:"pool,omitempty"`
	OS             string   `json:"os"`                // linux | darwin | windows
	Drivers        []string `json:"drivers,omitempty"` // web | desktop | hybrid-electron
	VCPUs          int      `json:"vcpus,omitempty"`
	MemoryGB       int      `json:"memoryGb,omitempty"`
	MaxConcurrency int      `json:"maxConcurrency,omitempty"`
}

// WorkerNode tracks a live multi-OS execution node, UNV-02 density cap, and heartbeat timestamp.
type WorkerNode struct {
	WorkerID       string    `json:"workerId"`
	TenantID       string    `json:"tenantId,omitempty"`
	Pool           string    `json:"pool,omitempty"`
	OS             string    `json:"os"`
	Drivers        []string  `json:"drivers"`
	VCPUs          int       `json:"vcpus"`
	MemoryGB       int       `json:"memoryGb"`
	MaxConcurrency int       `json:"maxConcurrency"`
	ActiveShards   int       `json:"activeShards"`
	Status         string    `json:"status"`
	LastHeartbeat  time.Time `json:"lastHeartbeat"`
	RegisteredAt   time.Time `json:"registeredAt"`
}

// ShardSpecInput describes one test shard to schedule onto a matching OS/driver worker pool.
type ShardSpecInput struct {
	TestID              string `json:"testId"`
	SpecPath            string `json:"specPath"`
	Driver              string `json:"driver,omitempty"`
	TargetOS            string `json:"targetOs,omitempty"`
	EstimatedDurationMS int64  `json:"estimatedDurationMs,omitempty"`
}

// EnqueueBatchRequest submits a batch of specs for LPT (Longest-Processing-Time) distributed sharding.
type EnqueueBatchRequest struct {
	BatchID     string           `json:"batchId"`
	SuiteID     string           `json:"suiteId,omitempty"`
	Env         string           `json:"env,omitempty"`
	MaxAttempts int              `json:"maxAttempts,omitempty"`
	Specs       []ShardSpecInput `json:"specs"`
}

// ShardJob tracks the distributed execution state, fencing lease token, and NFR-004 isolated session paths.
type ShardJob struct {
	JobID               string     `json:"jobId"`
	TenantID            string     `json:"tenantId"`
	BatchID             string     `json:"batchId"`
	SuiteID             string     `json:"suiteId,omitempty"`
	Env                 string     `json:"env,omitempty"`
	TestID              string     `json:"testId"`
	SpecPath            string     `json:"specPath"`
	Driver              string     `json:"driver"`
	TargetOS            string     `json:"targetOs"`
	EstimatedDurationMS int64      `json:"estimatedDurationMs"`
	SessionID           string     `json:"sessionId,omitempty"`
	StorageDir          string     `json:"storageDir,omitempty"`
	Status              string     `json:"status"`
	AssignedWorker      string     `json:"assignedWorker,omitempty"`
	Attempt             int        `json:"attempt"`
	MaxAttempts         int        `json:"maxAttempts"`
	LeaseToken          string     `json:"leaseToken,omitempty"`
	LeasedAt            *time.Time `json:"leasedAt,omitempty"`
	LastHeartbeat       *time.Time `json:"lastHeartbeat,omitempty"`
	CompletedAt         *time.Time `json:"completedAt,omitempty"`
	Result              *RunRecord `json:"result,omitempty"`
}

// ClaimRequest asks the coordinator for up to MaxCount queued shards compatible with WorkerID.
type ClaimRequest struct {
	WorkerID string `json:"workerId"`
	MaxCount int    `json:"maxCount,omitempty"`
}

// CompleteShardRequest submits an atomic fenced completion report from a worker.
type CompleteShardRequest struct {
	JobID      string    `json:"jobId"`
	WorkerID   string    `json:"workerId"`
	LeaseToken string    `json:"leaseToken"`
	Run        RunRecord `json:"run"`
}

// BatchStatus summarizes shard progress across queued, leased, completed, and failed shards.
type BatchStatus struct {
	BatchID   string     `json:"batchId"`
	TenantID  string     `json:"tenantId"`
	Total     int        `json:"total"`
	Queued    int        `json:"queued"`
	Leased    int        `json:"leased"`
	Completed int        `json:"completed"`
	Failed    int        `json:"failed"`
	Done      bool       `json:"done"`
	Shards    []ShardJob `json:"shards"`
}

// ReapReport summarizes timed-out workers detected and shards reassigned or failed during a heartbeat sweep.
type ReapReport struct {
	CheckedAtUTC    string   `json:"checkedAtUtc"`
	StaleWorkers    []string `json:"staleWorkers,omitempty"`
	ReassignedJobs  []string `json:"reassignedJobs,omitempty"`
	FailedExhausted []string `json:"failedExhausted,omitempty"`
}

// EnforceUNV02DensityCap enforces UNV-02 node session density (<= 4 concurrent sessions per 4-vCPU/8 GB node).
func EnforceUNV02DensityCap(vcpus, memoryGB, requested int) int {
	if vcpus <= 0 {
		vcpus = 4
	}
	if memoryGB <= 0 {
		memoryGB = 8
	}
	hwCap := vcpus
	if memCap := memoryGB / 2; memCap < hwCap {
		hwCap = memCap
	}
	if hwCap > UNV02MaxSessionsPer4vCPU8GB {
		hwCap = UNV02MaxSessionsPer4vCPU8GB
	}
	if hwCap < 1 {
		hwCap = 1
	}
	if requested <= 0 || requested > hwCap {
		return hwCap
	}
	return requested
}

// Scheduler coordinates distributed LPT sharding, multi-OS matching, heartbeat leases, and UNV-02/NFR-004 isolation.
type Scheduler struct {
	mu           sync.Mutex
	store        Store
	cfg          SchedulerConfig
	workers      map[string]*WorkerNode
	jobs         map[string]*ShardJob
	jobOrder     []string
	tenantLimits map[string]int
	tenantActive map[string]int
	seq          int64
}

// NewScheduler constructs a distributed Scheduler backed by Control Plane Store.
func NewScheduler(store Store, cfg SchedulerConfig) *Scheduler {
	if store == nil {
		store = NewMemoryStore(0)
	}
	if cfg.HeartbeatTimeout <= 0 {
		cfg.HeartbeatTimeout = DefaultHeartbeatTimeout
	}
	if cfg.DefaultMaxAttempts <= 0 {
		cfg.DefaultMaxAttempts = 3
	}
	if strings.TrimSpace(cfg.SessionRoot) == "" {
		cfg.SessionRoot = filepath.Join(".assay", "worker-sessions")
	}
	if cfg.NowFn == nil {
		cfg.NowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Scheduler{
		store:        store,
		cfg:          cfg,
		workers:      make(map[string]*WorkerNode),
		jobs:         make(map[string]*ShardJob),
		tenantLimits: make(map[string]int),
		tenantActive: make(map[string]int),
	}
}

// SetTenantConcurrencyLimit configures metered max concurrent leased shards per tenant (<= 0 unlimits).
func (s *Scheduler) SetTenantConcurrencyLimit(tenantID string, limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return
	}
	if limit <= 0 {
		delete(s.tenantLimits, tid)
		return
	}
	s.tenantLimits[tid] = limit
}

// RegisterWorker registers or refreshes a Linux/macOS/Windows worker node with UNV-02 density clamping.
func (s *Scheduler) RegisterWorker(req WorkerRegistrationRequest) (WorkerNode, error) {
	id := strings.TrimSpace(req.WorkerID)
	if id == "" {
		return WorkerNode{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "workerId is required"}
	}
	normOS, ok := normalizeWorkerOS(req.OS)
	if !ok {
		return WorkerNode{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: fmt.Sprintf("unsupported worker os %q (expected linux, darwin, or windows)", req.OS)}
	}
	vcpus := req.VCPUs
	if vcpus <= 0 {
		vcpus = 4
	}
	memGB := req.MemoryGB
	if memGB <= 0 {
		memGB = 8
	}
	capConc := EnforceUNV02DensityCap(vcpus, memGB, req.MaxConcurrency)
	drivers := normalizeDrivers(req.Drivers)
	pool := strings.TrimSpace(req.Pool)
	if pool == "" {
		pool = normOS + "-" + drivers[0]
	}

	now := s.cfg.NowFn().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, exists := s.workers[id]; exists {
		existing.TenantID = strings.TrimSpace(req.TenantID)
		existing.Pool = pool
		existing.OS = normOS
		existing.Drivers = drivers
		existing.VCPUs = vcpus
		existing.MemoryGB = memGB
		existing.MaxConcurrency = capConc
		existing.Status = WorkerStatusOnline
		existing.LastHeartbeat = now
		return cloneWorker(*existing), nil
	}

	node := &WorkerNode{
		WorkerID:       id,
		TenantID:       strings.TrimSpace(req.TenantID),
		Pool:           pool,
		OS:             normOS,
		Drivers:        drivers,
		VCPUs:          vcpus,
		MemoryGB:       memGB,
		MaxConcurrency: capConc,
		ActiveShards:   0,
		Status:         WorkerStatusOnline,
		LastHeartbeat:  now,
		RegisteredAt:   now,
	}
	s.workers[id] = node
	return cloneWorker(*node), nil
}

// ListWorkers lists registered workers visible to tenantID (dedicated tenant workers plus shared multi-tenant pools).
func (s *Scheduler) ListWorkers(tenantID string) []WorkerNode {
	tid := strings.TrimSpace(tenantID)
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []WorkerNode
	for _, w := range s.workers {
		if tid != "" && w.TenantID != "" && w.TenantID != tid {
			continue
		}
		out = append(out, cloneWorker(*w))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].WorkerID < out[j].WorkerID })
	return out
}

// EnqueueBatch partitions a suite into isolated ShardJobs ordered Longest-Processing-Time first.
func (s *Scheduler) EnqueueBatch(tenantID string, req EnqueueBatchRequest) (BatchStatus, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return BatchStatus{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	batchID := strings.TrimSpace(req.BatchID)
	if batchID == "" {
		batchID = "batch_" + randomHex(6)
	}
	if len(req.Specs) == 0 {
		return BatchStatus{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "specs list cannot be empty"}
	}
	maxAttempts := req.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = s.cfg.DefaultMaxAttempts
	}

	// Longest-Processing-Time-First ordering minimizes tail straggler latency across workers.
	indexed := make([]ShardSpecInput, len(req.Specs))
	copy(indexed, req.Specs)
	sort.SliceStable(indexed, func(i, j int) bool {
		return indexed[i].EstimatedDurationMS > indexed[j].EstimatedDurationMS
	})

	s.mu.Lock()
	defer s.mu.Unlock()

	for i, sp := range indexed {
		if strings.TrimSpace(sp.TestID) == "" || strings.TrimSpace(sp.SpecPath) == "" {
			return BatchStatus{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: fmt.Sprintf("spec #%d requires testId and specPath", i)}
		}
		drv := strings.ToLower(strings.TrimSpace(sp.Driver))
		if drv == "" {
			drv = "web"
		}
		targetOS := strings.ToLower(strings.TrimSpace(sp.TargetOS))
		if targetOS == "" {
			if drv == "web" {
				targetOS = "linux"
			} else {
				targetOS = "darwin"
			}
		}

		s.seq++
		jobID := fmt.Sprintf("shard_%s_%03d_%d", sanitizeSegment(batchID), i+1, s.seq)
		job := &ShardJob{
			JobID:               jobID,
			TenantID:            tid,
			BatchID:             batchID,
			SuiteID:             strings.TrimSpace(req.SuiteID),
			Env:                 strings.TrimSpace(req.Env),
			TestID:              strings.TrimSpace(sp.TestID),
			SpecPath:            strings.TrimSpace(sp.SpecPath),
			Driver:              drv,
			TargetOS:            targetOS,
			EstimatedDurationMS: sp.EstimatedDurationMS,
			Status:              ShardStatusQueued,
			MaxAttempts:         maxAttempts,
		}
		s.jobs[jobID] = job
		s.jobOrder = append(s.jobOrder, jobID)
	}

	return s.batchStatusLocked(tid, batchID), nil
}

// ClaimShards leases up to maxCount compatible QUEUED shards to workerID respecting UNV-02 and metered concurrency.
func (s *Scheduler) ClaimShards(workerID string, maxCount int) ([]ShardJob, error) {
	id := strings.TrimSpace(workerID)
	now := s.cfg.NowFn().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	w, ok := s.workers[id]
	if !ok {
		return nil, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("worker %q is not registered", id)}
	}
	if w.Status == WorkerStatusDraining {
		return nil, nil
	}
	if w.Status == WorkerStatusStale {
		w.Status = WorkerStatusOnline
	}
	w.LastHeartbeat = now

	avail := w.MaxConcurrency - w.ActiveShards
	if avail <= 0 {
		return nil, nil
	}
	if maxCount > 0 && maxCount < avail {
		avail = maxCount
	}

	var leased []ShardJob
	for _, jobID := range s.jobOrder {
		if len(leased) >= avail {
			break
		}
		job := s.jobs[jobID]
		if job == nil || job.Status != ShardStatusQueued {
			continue
		}
		if w.TenantID != "" && w.TenantID != job.TenantID {
			continue
		}
		if !workerSupportsShard(w, job) {
			continue
		}
		if limit, hasCap := s.tenantLimits[job.TenantID]; hasCap && s.tenantActive[job.TenantID] >= limit {
			continue
		}

		job.Attempt++
		leaseToken := "lease_" + randomHex(12)
		sessionID := fmt.Sprintf("%s_a%d_%s", job.JobID, job.Attempt, randomHex(4))
		storageDir := filepath.Join(s.cfg.SessionRoot, sanitizeSegment(job.TenantID), sessionID)

		job.Status = ShardStatusLeased
		job.AssignedWorker = w.WorkerID
		job.LeaseToken = leaseToken
		job.SessionID = sessionID
		job.StorageDir = storageDir
		ts := now
		job.LeasedAt = &ts
		job.LastHeartbeat = &ts

		w.ActiveShards++
		s.tenantActive[job.TenantID]++
		leased = append(leased, cloneShard(*job))
	}
	return leased, nil
}

// Heartbeat renews leases for workerID and its active leaseTokens (SRS-023 30s monitor).
func (s *Scheduler) Heartbeat(workerID string, leaseTokens []string) (int, error) {
	id := strings.TrimSpace(workerID)
	now := s.cfg.NowFn().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	w, ok := s.workers[id]
	if !ok {
		return 0, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("worker %q is not registered", id)}
	}
	if w.Status == WorkerStatusStale {
		w.Status = WorkerStatusOnline
	}
	w.LastHeartbeat = now

	tokenSet := make(map[string]bool, len(leaseTokens))
	for _, t := range leaseTokens {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			tokenSet[trimmed] = true
		}
	}

	renewed := 0
	for _, job := range s.jobs {
		if job.Status != ShardStatusLeased || job.AssignedWorker != id {
			continue
		}
		if len(tokenSet) == 0 || tokenSet[job.LeaseToken] {
			ts := now
			job.LastHeartbeat = &ts
			renewed++
		}
	}
	return renewed, nil
}

// ReapStaleWorkers marks timed-out workers STALE and reassigns unfinished shards without duplicate leases.
func (s *Scheduler) ReapStaleWorkers(now time.Time) ReapReport {
	if now.IsZero() {
		now = s.cfg.NowFn().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rep := ReapReport{CheckedAtUTC: now.UTC().Format(time.RFC3339)}
	staleWorkers := map[string]bool{}

	for _, w := range s.workers {
		if w.Status == WorkerStatusOnline && now.Sub(w.LastHeartbeat) >= s.cfg.HeartbeatTimeout {
			w.Status = WorkerStatusStale
			staleWorkers[w.WorkerID] = true
		}
	}

	for _, jobID := range s.jobOrder {
		job := s.jobs[jobID]
		if job == nil || job.Status != ShardStatusLeased || job.LastHeartbeat == nil {
			continue
		}
		if now.Sub(*job.LastHeartbeat) < s.cfg.HeartbeatTimeout {
			continue
		}

		if oldW, ok := s.workers[job.AssignedWorker]; ok {
			if oldW.ActiveShards > 0 {
				oldW.ActiveShards--
			}
			if oldW.Status == WorkerStatusOnline {
				oldW.Status = WorkerStatusStale
				staleWorkers[oldW.WorkerID] = true
			}
		}
		if s.tenantActive[job.TenantID] > 0 {
			s.tenantActive[job.TenantID]--
		}

		job.AssignedWorker = ""
		job.LeaseToken = ""
		job.LastHeartbeat = nil
		if job.Attempt < job.MaxAttempts {
			job.Status = ShardStatusQueued
			rep.ReassignedJobs = append(rep.ReassignedJobs, job.JobID)
		} else {
			job.Status = ShardStatusFailed
			ts := now.UTC()
			job.CompletedAt = &ts
			rep.FailedExhausted = append(rep.FailedExhausted, job.JobID)
		}
	}

	for id := range staleWorkers {
		rep.StaleWorkers = append(rep.StaleWorkers, id)
	}
	sort.Strings(rep.StaleWorkers)
	return rep
}

// CompleteShard validates the worker's fencing LeaseToken, records the RunRecord once, and frees capacity.
func (s *Scheduler) CompleteShard(ctx context.Context, req CompleteShardRequest) (ShardJob, error) {
	s.mu.Lock()
	job, ok := s.jobs[strings.TrimSpace(req.JobID)]
	if !ok {
		s.mu.Unlock()
		return ShardJob{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("shard %q not found", req.JobID)}
	}
	if job.Status != ShardStatusLeased || job.AssignedWorker != strings.TrimSpace(req.WorkerID) || job.LeaseToken != strings.TrimSpace(req.LeaseToken) {
		s.mu.Unlock()
		return ShardJob{}, &CloudError{
			Code:       ErrCodeStaleLease,
			HTTPStatus: http.StatusConflict,
			Message:    fmt.Sprintf("stale or invalid lease for shard %q (worker=%s)", req.JobID, req.WorkerID),
		}
	}

	now := s.cfg.NowFn().UTC()
	run := req.Run
	run.TenantID = job.TenantID
	if strings.TrimSpace(run.TestID) == "" {
		run.TestID = job.TestID
	}
	if strings.TrimSpace(run.RunID) == "" {
		run.RunID = job.BatchID + "_" + job.JobID
	}
	if strings.TrimSpace(run.SuiteID) == "" {
		run.SuiteID = job.SuiteID
	}
	if strings.TrimSpace(run.Env) == "" {
		run.Env = job.Env
	}
	if strings.TrimSpace(run.Driver) == "" {
		run.Driver = job.Driver
	}
	if strings.TrimSpace(run.SpecFile) == "" {
		run.SpecFile = job.SpecPath
	}
	if run.RecordedAt.IsZero() {
		run.RecordedAt = now
	}

	if w, ok := s.workers[job.AssignedWorker]; ok && w.ActiveShards > 0 {
		w.ActiveShards--
	}
	if s.tenantActive[job.TenantID] > 0 {
		s.tenantActive[job.TenantID]--
	}

	if run.Passed {
		job.Status = ShardStatusCompleted
	} else {
		job.Status = ShardStatusFailed
	}
	job.CompletedAt = &now
	job.LeaseToken = ""
	runCopy := run
	job.Result = &runCopy
	snapshot := cloneShard(*job)
	s.mu.Unlock()

	if _, _, err := s.store.RecordRun(ctx, run); err != nil {
		return snapshot, err
	}
	return snapshot, nil
}

// GetBatchStatus returns progress and shard details scoped strictly to tenantID and batchID.
func (s *Scheduler) GetBatchStatus(tenantID, batchID string) (BatchStatus, error) {
	tid := strings.TrimSpace(tenantID)
	bid := strings.TrimSpace(batchID)
	if tid == "" {
		return BatchStatus{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.batchStatusLocked(tid, bid)
	if st.Total == 0 {
		return BatchStatus{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: fmt.Sprintf("batch %q not found for tenant", bid)}
	}
	return st, nil
}

func (s *Scheduler) batchStatusLocked(tenantID, batchID string) BatchStatus {
	st := BatchStatus{BatchID: batchID, TenantID: tenantID}
	for _, jobID := range s.jobOrder {
		job := s.jobs[jobID]
		if job == nil || job.TenantID != tenantID || job.BatchID != batchID {
			continue
		}
		st.Total++
		switch job.Status {
		case ShardStatusQueued:
			st.Queued++
		case ShardStatusLeased:
			st.Leased++
		case ShardStatusCompleted:
			st.Completed++
		case ShardStatusFailed:
			st.Failed++
		}
		st.Shards = append(st.Shards, cloneShard(*job))
	}
	st.Done = st.Total > 0 && st.Queued == 0 && st.Leased == 0
	return st
}

func workerSupportsShard(w *WorkerNode, job *ShardJob) bool {
	if w.OS != job.TargetOS {
		return false
	}
	for _, d := range w.Drivers {
		if d == job.Driver {
			return true
		}
	}
	return false
}

func normalizeWorkerOS(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "linux":
		return "linux", true
	case "darwin", "macos":
		return "darwin", true
	case "windows", "win32":
		return "windows", true
	default:
		return "", false
	}
}

func normalizeDrivers(in []string) []string {
	if len(in) == 0 {
		return []string{"web"}
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range in {
		norm := strings.ToLower(strings.TrimSpace(d))
		if norm != "" && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return []string{"web"}
	}
	return out
}

func cloneWorker(w WorkerNode) WorkerNode {
	w.Drivers = append([]string(nil), w.Drivers...)
	return w
}

func cloneShard(j ShardJob) ShardJob {
	if j.Result != nil {
		cp := *j.Result
		j.Result = &cp
	}
	return j
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
