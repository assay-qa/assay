package cloud

import (
	"context"
	"fmt"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/triage"
)

const (
	// DefaultHostedRetentionDays defines the hosted Evidence Bundle TTL (TSD §6.2).
	DefaultHostedRetentionDays = 90
	// DefaultPresignTTL defines how long presigned S3/GCS upload URLs stay valid.
	DefaultPresignTTL = 15 * time.Minute

	// StorageProviderS3 targets Amazon S3 / S3-compatible object stores.
	StorageProviderS3 = "s3"
	// StorageProviderGCS targets Google Cloud Storage buckets.
	StorageProviderGCS = "gcs"
	// StorageProviderLocal targets local filesystem object storage for single-node dev/test.
	StorageProviderLocal = "local"

	// Canonical Control Plane error codes.
	ErrCodeRedactionRequired = evidence.ErrCodeRedaction
	ErrCodeTenantRequired    = "ASY-CLOUD-TENANT"
	ErrCodeUnauthorized      = "ASY-CLOUD-AUTH"
	ErrCodeForbidden         = "ASY-CLOUD-FORBIDDEN"
	ErrCodeNotFound          = "ASY-CLOUD-NOT_FOUND"
	ErrCodeBadRequest        = "ASY-CLOUD-BAD_REQ"
	ErrCodeCertExpired       = "ASY-AUTH-CERT_EXPIRED"
	ErrCodeSSOInvalid        = "ASY-AUTH-SSO_INVALID"
	ErrCodeAssertionExpired  = "ASY-AUTH-ASSERTION_EXPIRED"
	ErrCodeRoleDenied        = "ASY-AUTH-ROLE_DENIED"
	ErrCodeScopeDenied        = "ASY-AUTH-SCOPE_DENIED"
	ErrCodeAuditUnavailable   = "ASY-AUD-001"
	ErrCodeResidencyViolation = "ASY-VPC-RESIDENCY"
	ErrCodeWORMLocked         = "ASY-VPC-WORM_LOCKED"
	ErrCodeEgressBlocked      = "ASY-VPC-EGRESS_BLOCKED"

	RoleViewer  = "viewer"
	RoleAuthor  = "author"
	RoleAnalyst = "analyst" // Legacy alias normalized to RoleAuthor for 4-role RBAC compatibility.
	RoleLead    = "lead"
	RoleAdmin   = "admin"
)

// CloudError represents an HTTP/domain error emitted by Control Plane endpoints.
type CloudError struct {
	Code       string `json:"errorCode"`
	HTTPStatus int    `json:"-"`
	Message    string `json:"error"`
}

func (e *CloudError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// TenantIdentity identifies an authenticated tenant caller resolved from Bearer token, SSO session, or SCIM credentials.
type TenantIdentity struct {
	TenantID   string   `json:"tenantId"`
	Role       string   `json:"role,omitempty"`
	Actor      string   `json:"actor,omitempty"`
	UserID     string   `json:"userId,omitempty"`
	Email      string   `json:"email,omitempty"`
	AuthSource string   `json:"authSource,omitempty"` // "static_token" | "saml" | "oidc" | "cli_token"
	Groups     []string `json:"groups,omitempty"`
	Scopes     []string `json:"scopes,omitempty"`
}

// IsViewerOnly reports whether ident is an unlimited free read-only Viewer/PM seat.
func (id TenantIdentity) IsViewerOnly() bool {
	norm, ok := NormalizeRole(id.Role)
	return !ok || norm == RoleViewer
}

// CanAdmin reports whether ident holds Lead or Admin privileges.
func (id TenantIdentity) CanAdmin() bool {
	norm, ok := NormalizeRole(id.Role)
	return ok && (norm == RoleAdmin || norm == RoleLead)
}

// SuiteRecord maps to the SRS §5 SUITE entity partitioned by TenantID.
type SuiteRecord struct {
	TenantID      string    `json:"tenantId"`
	SuiteID       string    `json:"suiteId"`
	Name          string    `json:"name"`
	Repo          string    `json:"repo,omitempty"`
	DefaultBranch string    `json:"defaultBranch,omitempty"`
	Env           string    `json:"env,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// TestRecord maps to the SRS §5 TEST entity partitioned by TenantID.
type TestRecord struct {
	TenantID  string    `json:"tenantId"`
	TestID    string    `json:"testId"`
	SuiteID   string    `json:"suiteId,omitempty"`
	Title     string    `json:"title"`
	Driver    string    `json:"driver,omitempty"`
	SpecPath  string    `json:"specPath,omitempty"`
	ACRefs    []string  `json:"acRefs,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// RunRecord maps to the SRS §5 RUN entity partitioned by TenantID.
type RunRecord struct {
	TenantID    string    `json:"tenantId"`
	RunID       string    `json:"runId"`
	SuiteID     string    `json:"suiteId,omitempty"`
	TestID      string    `json:"testId"`
	SpecFile    string    `json:"specFile,omitempty"`
	Env         string    `json:"env,omitempty"`
	Driver      string    `json:"driver,omitempty"`
	FinalState  string    `json:"finalState"`
	Passed      bool      `json:"passed"`
	FlakyPass   bool      `json:"flakyPass,omitempty"`
	RetriesUsed int       `json:"retriesUsed,omitempty"`
	LLMCalls    int       `json:"llmCalls,omitempty"`
	LLMCostUSD  float64   `json:"llmCostUsd,omitempty"`
	ErrorCode   string    `json:"errorCode,omitempty"`
	DurationMS  int64     `json:"durationMs,omitempty"`
	BuildSHA    string    `json:"buildSha,omitempty"`
	RecordedAt  time.Time `json:"recordedAt"`
}

// EvidenceRecord maps to the SRS §5 EVIDENCE entity enforcing SRS-013 redaction and TSD §6.2 90-day expiry.
type EvidenceRecord struct {
	TenantID          string            `json:"tenantId"`
	EvidenceID        string            `json:"evidenceId"`
	RunID             string            `json:"runId"`
	TestID            string            `json:"testId"`
	RedactionVerified bool              `json:"redactionVerified"`
	StorageProvider   string            `json:"storageProvider"`
	Bucket            string            `json:"bucket"`
	ObjectPrefix      string            `json:"objectPrefix"`
	Manifest          evidence.Manifest `json:"manifest"`
	ArtifactPaths     []string          `json:"artifactPaths,omitempty"`
	Status            string            `json:"status"` // "PENDING_UPLOAD" | "AVAILABLE" | "DELETED"
	RetentionDays     int               `json:"retentionDays"`
	DataRegion        string            `json:"dataRegion,omitempty"`
	WORMLocked        bool              `json:"wormLocked,omitempty"`
	CreatedAt         time.Time         `json:"createdAt"`
	UploadedAt        *time.Time        `json:"uploadedAt,omitempty"`
	ExpiresAt         time.Time         `json:"expiresAt"`
	DeletedAt         *time.Time        `json:"deletedAt,omitempty"`
}

// FlakeRecordEntry maps to the SRS §5 FLAKE_RECORD entity scoped by TenantID.
type FlakeRecordEntry struct {
	TenantID string `json:"tenantId"`
	triage.FlakeRecord
}

// ApprovalRecord maps to the SRS §5 APPROVAL entity enforcing ADR-007 two-tier RBAC.
type ApprovalRecord struct {
	TenantID             string         `json:"tenantId"`
	ApprovalID           string         `json:"approvalId"`
	RunID                string         `json:"runId"`
	TestID               string         `json:"testId"`
	SpecFile             string         `json:"specFile,omitempty"`
	PatchType            heal.PatchType `json:"patchType"`
	RequiresLeadApproval bool           `json:"requiresLeadApproval"`
	Status               string         `json:"status"`
	ApprovedByRole       string         `json:"approvedByRole,omitempty"`
	ApprovedByActor      string         `json:"approvedByActor,omitempty"`
	AuditReason          string         `json:"auditReason,omitempty"`
	Draft                heal.HealDraft `json:"draft"`
	CreatedAt            time.Time      `json:"createdAt"`
	UpdatedAt            time.Time      `json:"updatedAt"`
	DecidedAt            *time.Time     `json:"decidedAt,omitempty"`
}

// AcceptanceCriterionRecord maps to the SRS §5 ACCEPTANCE_CRITERION entity scoped by TenantID.
type AcceptanceCriterionRecord struct {
	TenantID      string    `json:"tenantId"`
	ACID          string    `json:"acId"`
	SuiteID       string    `json:"suiteId,omitempty"`
	Title         string    `json:"title"`
	SourceRef     string    `json:"sourceRef,omitempty"`
	Status        string    `json:"status,omitempty"`
	LinkedTestIDs []string  `json:"linkedTestIds,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// ModelInvocationRecord maps to the SRS §5 MODEL_INVOCATION cost & latency ledger entity.
type ModelInvocationRecord struct {
	TenantID     string    `json:"tenantId"`
	InvocationID string    `json:"invocationId"`
	RunID        string    `json:"runId,omitempty"`
	TestID       string    `json:"testId,omitempty"`
	RoleID       string    `json:"roleId"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	TokensIn     int       `json:"tokensIn"`
	TokensOut    int       `json:"tokensOut"`
	CostUSD      float64   `json:"costUsd"`
	LatencyMS    int64     `json:"latencyMs"`
	RecordedAt   time.Time `json:"recordedAt"`
}

// ArtifactFileSpec describes one scrubbed Evidence Bundle file requested for presigned PUT upload.
type ArtifactFileSpec struct {
	RelPath     string `json:"relPath"`
	ContentType string `json:"contentType,omitempty"`
	SizeBytes   int64  `json:"sizeBytes,omitempty"`
}

// PresignUploadRequest requests presigned S3/GCS upload URLs for a verified Evidence Bundle.
type PresignUploadRequest struct {
	Manifest evidence.Manifest  `json:"manifest"`
	Files    []ArtifactFileSpec `json:"files,omitempty"`
}

// PresignedUploadPart represents one presigned PUT upload target.
type PresignedUploadPart struct {
	RelPath     string            `json:"relPath"`
	ObjectKey   string            `json:"objectKey"`
	Method      string            `json:"method"`
	UploadURL   string            `json:"uploadUrl"`
	ContentType string            `json:"contentType,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// PresignUploadResponse returns hosted storage metadata and presigned upload URLs.
type PresignUploadResponse struct {
	Evidence      EvidenceRecord        `json:"evidence"`
	UploadParts   []PresignedUploadPart `json:"uploadParts"`
	ExpiresAtUTC  string                `json:"expiresAtUtc"`
	RetentionDays int                   `json:"retentionDays"`
}

// RetentionPurgeReport summarizes 90-day hosted Evidence Bundle expiry cleanup.
type RetentionPurgeReport struct {
	CheckedAtUTC   string   `json:"checkedAtUtc"`
	PurgedCount    int      `json:"purgedCount"`
	PurgedPrefixes []string `json:"purgedPrefixes,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
}

// Store abstracts multi-tenant Control Plane persistence (MemoryStore or PostgresStore).
type Store interface {
	UpsertSuite(ctx context.Context, suite SuiteRecord) (SuiteRecord, error)
	ListSuites(ctx context.Context, tenantID string) ([]SuiteRecord, error)

	UpsertTest(ctx context.Context, test TestRecord) (TestRecord, error)
	ListTests(ctx context.Context, tenantID, suiteID string) ([]TestRecord, error)

	RecordRun(ctx context.Context, run RunRecord) (RunRecord, FlakeRecordEntry, error)
	ListRuns(ctx context.Context, tenantID, testID string, limit int) ([]RunRecord, error)
	ListFlakeRecords(ctx context.Context, tenantID string) ([]FlakeRecordEntry, error)

	PutEvidence(ctx context.Context, rec EvidenceRecord) (EvidenceRecord, error)
	CompleteEvidence(ctx context.Context, tenantID, evidenceID string, uploadedAt time.Time) (EvidenceRecord, error)
	GetEvidence(ctx context.Context, tenantID, evidenceID string) (EvidenceRecord, bool, error)
	ListEvidence(ctx context.Context, tenantID, runID string) ([]EvidenceRecord, error)
	PurgeExpiredEvidence(ctx context.Context, now time.Time) ([]EvidenceRecord, error)

	UpsertApproval(ctx context.Context, rec ApprovalRecord) (ApprovalRecord, error)
	ListApprovals(ctx context.Context, tenantID, status string) ([]ApprovalRecord, error)
	DecideApproval(ctx context.Context, tenantID, approvalID, decision, role, actor, comment string, now time.Time) (ApprovalRecord, error)

	UpsertAcceptanceCriterion(ctx context.Context, ac AcceptanceCriterionRecord) (AcceptanceCriterionRecord, error)
	ListAcceptanceCriteria(ctx context.Context, tenantID, suiteID string) ([]AcceptanceCriterionRecord, error)

	RecordModelInvocation(ctx context.Context, inv ModelInvocationRecord) (ModelInvocationRecord, error)
	ListModelInvocations(ctx context.Context, tenantID, runID string) ([]ModelInvocationRecord, error)
}
