package cloud

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ServerConfig configures the multi-tenant Team Cloud Control Plane HTTP API.
type ServerConfig struct {
	Store          Store
	Scheduler      *Scheduler
	Pipeline       *ArtifactPipeline
	ObjectStore    ObjectStore
	StorageConfig  ObjectStorageConfig
	TenantTokens   map[string]TenantIdentity
	RetentionNowFn func() time.Time
}

// Server exposes authenticated, tenant-isolated REST endpoints for SRS §5 Control Plane entities
// and the redacted hosted Evidence Bundle pipeline (SRS §8 Topology 3).
type Server struct {
	cfg       ServerConfig
	store     Store
	scheduler *Scheduler
	objStore  ObjectStore
	pipeline  *ArtifactPipeline
}

// NewServer constructs a Control Plane HTTP Server with safe defaults.
func NewServer(cfg ServerConfig) (*Server, error) {
	store := cfg.Store
	if store == nil {
		store = NewMemoryStore(0)
	}
	scheduler := cfg.Scheduler
	if scheduler == nil {
		scheduler = NewScheduler(store, SchedulerConfig{NowFn: cfg.RetentionNowFn})
	}
	objStore := cfg.ObjectStore
	if objStore == nil {
		if strings.TrimSpace(cfg.StorageConfig.LocalRoot) != "" {
			objStore = NewLocalObjectStore(cfg.StorageConfig.LocalRoot)
		} else {
			objStore = NewMemoryObjectStore()
		}
	}
	pipeline := cfg.Pipeline
	if pipeline == nil {
		pipeline = NewArtifactPipeline(cfg.StorageConfig, store, objStore)
	}
	return &Server{
		cfg:       cfg,
		store:     store,
		scheduler: scheduler,
		objStore:  objStore,
		pipeline:  pipeline,
	}, nil
}

// Handler returns the http.Handler enforcing Bearer tenant authentication and tenant scoping.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/healthz" && r.Method == http.MethodGet {
			writeCloudJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "assay-cloud-control-plane"})
			return
		}

		ident, ok := s.authenticate(r)
		if !ok {
			writeCloudError(w, &CloudError{
				Code:       ErrCodeUnauthorized,
				HTTPStatus: http.StatusUnauthorized,
				Message:    "missing or invalid Bearer tenant token",
			})
			return
		}

		switch {
		case p == "/api/v1/suites" && r.Method == http.MethodGet:
			items, err := s.store.ListSuites(r.Context(), ident.TenantID)
			handleStoreResult(w, map[string]any{"suites": items}, err)
		case p == "/api/v1/suites" && r.Method == http.MethodPost:
			var rec SuiteRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			saved, err := s.store.UpsertSuite(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/tests" && r.Method == http.MethodGet:
			items, err := s.store.ListTests(r.Context(), ident.TenantID, r.URL.Query().Get("suiteId"))
			handleStoreResult(w, map[string]any{"tests": items}, err)
		case p == "/api/v1/tests" && r.Method == http.MethodPost:
			var rec TestRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			saved, err := s.store.UpsertTest(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/runs" && r.Method == http.MethodGet:
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			items, err := s.store.ListRuns(r.Context(), ident.TenantID, r.URL.Query().Get("testId"), limit)
			handleStoreResult(w, map[string]any{"runs": items}, err)
		case p == "/api/v1/runs" && r.Method == http.MethodPost:
			var rec RunRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			savedRun, flake, err := s.store.RecordRun(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, map[string]any{"run": savedRun, "flake": flake}, err)

		case p == "/api/v1/flakes" && r.Method == http.MethodGet:
			items, err := s.store.ListFlakeRecords(r.Context(), ident.TenantID)
			handleStoreResult(w, map[string]any{"flakes": items}, err)

		case p == "/api/v1/evidence/presign" && r.Method == http.MethodPost:
			var req PresignUploadRequest
			if !decodeJSONBody(w, r, 4<<20, &req) {
				return
			}
			res, err := s.pipeline.PresignUpload(r.Context(), ident.TenantID, req)
			handleStoreResultCode(w, http.StatusCreated, res, err)
		case p == "/api/v1/evidence/purge-expired" && r.Method == http.MethodPost:
			now := time.Now().UTC()
			if s.cfg.RetentionNowFn != nil {
				now = s.cfg.RetentionNowFn().UTC()
			}
			rep, err := s.pipeline.PurgeExpired(r.Context(), now)
			handleStoreResult(w, rep, err)
		case p == "/api/v1/evidence" && r.Method == http.MethodGet:
			items, err := s.store.ListEvidence(r.Context(), ident.TenantID, r.URL.Query().Get("runId"))
			handleStoreResult(w, map[string]any{"evidence": items}, err)
		case strings.HasPrefix(p, "/api/v1/evidence/") && strings.HasSuffix(p, "/complete") && r.Method == http.MethodPost:
			evidenceID := strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/evidence/"), "/complete")
			rec, err := s.pipeline.CompleteUpload(r.Context(), ident.TenantID, strings.TrimSpace(evidenceID))
			handleStoreResult(w, rec, err)
		case strings.HasPrefix(p, "/api/v1/evidence/") && r.Method == http.MethodGet:
			evidenceID := strings.TrimSpace(strings.TrimPrefix(p, "/api/v1/evidence/"))
			rec, found, err := s.store.GetEvidence(r.Context(), ident.TenantID, evidenceID)
			if err != nil {
				writeCloudError(w, err)
				return
			}
			if !found {
				writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "evidence bundle not found"})
				return
			}
			writeCloudJSON(w, http.StatusOK, rec)
		case strings.HasPrefix(p, "/api/v1/storage/objects/") && r.Method == http.MethodPut:
			objKey := strings.TrimPrefix(p, "/api/v1/storage/objects/")
			if !strings.HasPrefix(cleanObjectKey(objKey), "tenants/"+sanitizeSegment(ident.TenantID)+"/") {
				writeCloudError(w, &CloudError{Code: ErrCodeUnauthorized, HTTPStatus: http.StatusForbidden, Message: "cross-tenant object upload forbidden"})
				return
			}
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
			if err != nil {
				writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: err.Error()})
				return
			}
			if err := s.objStore.PutObject(r.Context(), objKey, r.Header.Get("Content-Type"), raw); err != nil {
				writeCloudError(w, err)
				return
			}
			writeCloudJSON(w, http.StatusOK, map[string]any{"stored": true, "objectKey": objKey, "bytes": len(raw)})

		case p == "/api/v1/approvals" && r.Method == http.MethodGet:
			items, err := s.store.ListApprovals(r.Context(), ident.TenantID, r.URL.Query().Get("status"))
			handleStoreResult(w, map[string]any{"approvals": items}, err)
		case p == "/api/v1/approvals" && r.Method == http.MethodPost:
			var rec ApprovalRecord
			if !decodeJSONBody(w, r, 2<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			saved, err := s.store.UpsertApproval(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)
		case strings.HasPrefix(p, "/api/v1/approvals/") && strings.HasSuffix(p, "/decide") && r.Method == http.MethodPost:
			approvalID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/approvals/"), "/decide"))
			var body struct {
				Decision string `json:"decision"`
				Role     string `json:"role"`
				Comment  string `json:"comment"`
			}
			if !decodeJSONBody(w, r, 64<<10, &body) {
				return
			}
			role := strings.TrimSpace(body.Role)
			if role == "" {
				role = ident.Role
			}
			saved, err := s.store.DecideApproval(r.Context(), ident.TenantID, approvalID, body.Decision, role, ident.Actor, body.Comment, time.Now().UTC())
			handleStoreResult(w, map[string]any{"approval": saved}, err)

		case p == "/api/v1/acceptance-criteria" && r.Method == http.MethodGet:
			items, err := s.store.ListAcceptanceCriteria(r.Context(), ident.TenantID, r.URL.Query().Get("suiteId"))
			handleStoreResult(w, map[string]any{"acceptanceCriteria": items}, err)
		case p == "/api/v1/acceptance-criteria" && r.Method == http.MethodPost:
			var rec AcceptanceCriterionRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			saved, err := s.store.UpsertAcceptanceCriterion(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/model-invocations" && r.Method == http.MethodGet:
			items, err := s.store.ListModelInvocations(r.Context(), ident.TenantID, r.URL.Query().Get("runId"))
			handleStoreResult(w, map[string]any{"modelInvocations": items}, err)
		case p == "/api/v1/model-invocations" && r.Method == http.MethodPost:
			var rec ModelInvocationRecord
			if !decodeJSONBody(w, r, 1<<20, &rec) {
				return
			}
			rec.TenantID = ident.TenantID
			saved, err := s.store.RecordModelInvocation(r.Context(), rec)
			handleStoreResultCode(w, http.StatusCreated, saved, err)

		case p == "/api/v1/workers/register" && r.Method == http.MethodPost:
			var req WorkerRegistrationRequest
			if !decodeJSONBody(w, r, 256<<10, &req) {
				return
			}
			node, err := s.scheduler.RegisterWorker(req)
			handleStoreResultCode(w, http.StatusCreated, node, err)
		case p == "/api/v1/workers" && r.Method == http.MethodGet:
			writeCloudJSON(w, http.StatusOK, map[string]any{"workers": s.scheduler.ListWorkers(ident.TenantID)})
		case strings.HasPrefix(p, "/api/v1/workers/") && strings.HasSuffix(p, "/heartbeat") && r.Method == http.MethodPost:
			workerID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/workers/"), "/heartbeat"))
			var body struct {
				LeaseTokens []string `json:"leaseTokens"`
			}
			if !decodeJSONBody(w, r, 256<<10, &body) {
				return
			}
			renewed, err := s.scheduler.Heartbeat(workerID, body.LeaseTokens)
			handleStoreResult(w, map[string]any{"renewed": renewed}, err)

		case p == "/api/v1/shards/enqueue" && r.Method == http.MethodPost:
			var req EnqueueBatchRequest
			if !decodeJSONBody(w, r, 4<<20, &req) {
				return
			}
			st, err := s.scheduler.EnqueueBatch(ident.TenantID, req)
			handleStoreResultCode(w, http.StatusCreated, st, err)
		case p == "/api/v1/shards/claim" && r.Method == http.MethodPost:
			var req ClaimRequest
			if !decodeJSONBody(w, r, 64<<10, &req) {
				return
			}
			shards, err := s.scheduler.ClaimShards(req.WorkerID, req.MaxCount)
			handleStoreResult(w, map[string]any{"shards": shards}, err)
		case p == "/api/v1/shards/reap" && r.Method == http.MethodPost:
			now := time.Now().UTC()
			if s.cfg.RetentionNowFn != nil {
				now = s.cfg.RetentionNowFn().UTC()
			}
			writeCloudJSON(w, http.StatusOK, s.scheduler.ReapStaleWorkers(now))
		case strings.HasPrefix(p, "/api/v1/shards/batches/") && r.Method == http.MethodGet:
			batchID := strings.TrimSpace(strings.TrimPrefix(p, "/api/v1/shards/batches/"))
			st, err := s.scheduler.GetBatchStatus(ident.TenantID, batchID)
			handleStoreResult(w, st, err)
		case strings.HasPrefix(p, "/api/v1/shards/") && strings.HasSuffix(p, "/complete") && r.Method == http.MethodPost:
			jobID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/api/v1/shards/"), "/complete"))
			var req CompleteShardRequest
			if !decodeJSONBody(w, r, 2<<20, &req) {
				return
			}
			if req.JobID == "" {
				req.JobID = jobID
			}
			job, err := s.scheduler.CompleteShard(r.Context(), req)
			handleStoreResult(w, map[string]any{"shard": job}, err)

		default:
			writeCloudError(w, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "unknown control plane endpoint"})
		}
	})
}

func (s *Server) authenticate(r *http.Request) (TenantIdentity, bool) {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return TenantIdentity{}, false
	}
	token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	if token == "" {
		return TenantIdentity{}, false
	}
	ident, ok := s.cfg.TenantTokens[token]
	if !ok || strings.TrimSpace(ident.TenantID) == "" {
		return TenantIdentity{}, false
	}
	return ident, true
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(dst); err != nil {
		writeCloudError(w, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "invalid JSON body: " + err.Error()})
		return false
	}
	return true
}

func handleStoreResult(w http.ResponseWriter, payload any, err error) {
	handleStoreResultCode(w, http.StatusOK, payload, err)
}

func handleStoreResultCode(w http.ResponseWriter, status int, payload any, err error) {
	if err != nil {
		writeCloudError(w, err)
		return
	}
	writeCloudJSON(w, status, payload)
}

func writeCloudError(w http.ResponseWriter, err error) {
	var ce *CloudError
	if errors.As(err, &ce) {
		status := ce.HTTPStatus
		if status <= 0 {
			status = http.StatusBadRequest
		}
		writeCloudJSON(w, status, ce)
		return
	}
	writeCloudJSON(w, http.StatusInternalServerError, CloudError{
		Code:       "ASY-CLOUD-ERR",
		HTTPStatus: http.StatusInternalServerError,
		Message:    err.Error(),
	})
}

func writeCloudJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
