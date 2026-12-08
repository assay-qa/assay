package cloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
)

// ObjectStorageConfig configures S3, GCS, or local hosted Evidence Bundle object storage.
type ObjectStorageConfig struct {
	Provider        string        `json:"provider"`
	Bucket          string        `json:"bucket"`
	Region          string        `json:"region,omitempty"`
	Endpoint        string        `json:"endpoint,omitempty"`
	AccessKeyID     string        `json:"accessKeyId,omitempty"`
	SecretAccessKey string        `json:"-"`
	PresignTTL      time.Duration `json:"presignTtl,omitempty"`
	RetentionDays   int           `json:"retentionDays,omitempty"`
	LocalRoot       string        `json:"localRoot,omitempty"`
}

// ObjectStore abstracts hosted object storage operations (put, prefix deletion, listing).
type ObjectStore interface {
	PutObject(ctx context.Context, key, contentType string, data []byte) error
	DeletePrefix(ctx context.Context, prefix string) (int, error)
	ListPrefix(ctx context.Context, prefix string) ([]string, error)
}

// MemoryObjectStore implements thread-safe in-memory object storage for unit & integration tests.
type MemoryObjectStore struct {
	mu      sync.RWMutex
	objects map[string][]byte
}

// NewMemoryObjectStore creates a MemoryObjectStore.
func NewMemoryObjectStore() *MemoryObjectStore {
	return &MemoryObjectStore{objects: make(map[string][]byte)}
}

// PutObject stores raw object bytes under key.
func (s *MemoryObjectStore) PutObject(_ context.Context, key, _ string, data []byte) error {
	clean := cleanObjectKey(key)
	if clean == "" {
		return fmt.Errorf("object key cannot be empty")
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	s.mu.Lock()
	s.objects[clean] = cp
	s.mu.Unlock()
	return nil
}

// DeletePrefix deletes all stored objects matching prefix and returns the deleted count.
func (s *MemoryObjectStore) DeletePrefix(_ context.Context, prefix string) (int, error) {
	clean := cleanObjectKey(prefix)
	if clean == "" {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	deleted := 0
	for k := range s.objects {
		if strings.HasPrefix(k, clean) {
			delete(s.objects, k)
			deleted++
		}
	}
	return deleted, nil
}

// ListPrefix returns sorted object keys matching prefix.
func (s *MemoryObjectStore) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	clean := cleanObjectKey(prefix)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var keys []string
	for k := range s.objects {
		if clean == "" || strings.HasPrefix(k, clean) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// LocalObjectStore stores Evidence Bundle artifacts cleanly under a root filesystem directory.
type LocalObjectStore struct {
	root string
}

// NewLocalObjectStore creates a LocalObjectStore rooted at dir.
func NewLocalObjectStore(dir string) *LocalObjectStore {
	return &LocalObjectStore{root: strings.TrimSpace(dir)}
}

// PutObject writes data safely inside LocalObjectStore's root.
func (s *LocalObjectStore) PutObject(_ context.Context, key, _ string, data []byte) error {
	clean := cleanObjectKey(key)
	if clean == "" {
		return fmt.Errorf("invalid object key %q", key)
	}
	target := filepath.Join(s.root, filepath.FromSlash(clean))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o600)
}

// DeletePrefix recursively removes a tenant/run object prefix directory during 90-day retention sweeps.
func (s *LocalObjectStore) DeletePrefix(_ context.Context, prefix string) (int, error) {
	clean := strings.TrimSuffix(cleanObjectKey(prefix), "/")
	if clean == "" {
		return 0, nil
	}
	target := filepath.Join(s.root, filepath.FromSlash(clean))
	count := 0
	_ = filepath.WalkDir(target, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			count++
		}
		return nil
	})
	if err := os.RemoveAll(target); err != nil {
		return 0, err
	}
	return count, nil
}

// ListPrefix lists relative object keys matching prefix under LocalObjectStore.
func (s *LocalObjectStore) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	clean := strings.TrimSuffix(cleanObjectKey(prefix), "/")
	startDir := s.root
	if clean != "" {
		startDir = filepath.Join(s.root, filepath.FromSlash(clean))
	}
	var out []string
	if _, err := os.Stat(startDir); os.IsNotExist(err) {
		return nil, nil
	}
	err := filepath.WalkDir(startDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		rel, rErr := filepath.Rel(s.root, p)
		if rErr != nil {
			return rErr
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	return out, err
}

// ArtifactPipeline enforces SRS-013 redaction verification, generates presigned S3/GCS PUT URLs,
// and cleans up 90-day expired Evidence Bundles (TSD §6.2).
type ArtifactPipeline struct {
	cfg      ObjectStorageConfig
	store    Store
	objStore ObjectStore
	residency *RegionalStorageRouter
	nowFn    func() time.Time
}

// NewArtifactPipeline constructs an ArtifactPipeline with 90-day retention defaults.
func NewArtifactPipeline(cfg ObjectStorageConfig, store Store, objStore ObjectStore) *ArtifactPipeline {
	if strings.TrimSpace(cfg.Provider) == "" {
		cfg.Provider = StorageProviderS3
	}
	if strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PresignTTL <= 0 {
		cfg.PresignTTL = DefaultPresignTTL
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = DefaultHostedRetentionDays
	}
	if objStore == nil {
		if strings.TrimSpace(cfg.LocalRoot) != "" {
			objStore = NewLocalObjectStore(cfg.LocalRoot)
		} else {
			objStore = NewMemoryObjectStore()
		}
	}
	return &ArtifactPipeline{
		cfg:      cfg,
		store:    store,
		objStore: objStore,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
}

// SetResidencyRouter attaches a RegionalStorageRouter to enforce EU/US pinning and WORM retention.
func (p *ArtifactPipeline) SetResidencyRouter(r *RegionalStorageRouter) {
	p.residency = r
}

// AttemptEarlyDelete rejects premature deletion when WORM retention has not yet expired (TSD §6.2).
func (p *ArtifactPipeline) AttemptEarlyDelete(ctx context.Context, tenantID, evidenceID string, now time.Time) error {
	if now.IsZero() {
		now = p.nowFn().UTC()
	}
	rec, found, err := p.store.GetEvidence(ctx, tenantID, evidenceID)
	if err != nil {
		return err
	}
	if !found {
		return &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "evidence bundle not found"}
	}
	if rec.WORMLocked && now.Before(rec.ExpiresAt) {
		return &CloudError{
			Code:       ErrCodeWORMLocked,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("evidence bundle %q is WORM-locked until %s (TSD §6.2)", evidenceID, rec.ExpiresAt.Format(time.RFC3339)),
		}
	}
	if p.objStore != nil {
		_, _ = p.objStore.DeletePrefix(ctx, rec.ObjectPrefix)
	}
	return nil
}

// PresignUpload validates manifest redaction (failing closed with ASY-SEC-REDACT), computes regional pinning & expiry,
// stores PENDING_UPLOAD Evidence metadata, and returns presigned PUT upload URLs for S3 or GCS.
func (p *ArtifactPipeline) PresignUpload(ctx context.Context, tenantID string, req PresignUploadRequest) (PresignUploadResponse, error) {
	if strings.TrimSpace(tenantID) == "" {
		return PresignUploadResponse{}, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	if !req.Manifest.RedactionSummary.RedactionVerified {
		return PresignUploadResponse{}, &CloudError{
			Code:       ErrCodeRedactionRequired,
			HTTPStatus: http.StatusUnprocessableEntity,
			Message:    "refusing Evidence Bundle upload: manifest.redactionSummary.redactionVerified=true is required (SRS-013)",
		}
	}
	if err := evidence.ValidateManifest(&req.Manifest); err != nil {
		return PresignUploadResponse{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: err.Error()}
	}

	effCfg, pol, resErr := p.residency.ResolveForTenant(tenantID, p.cfg)
	if resErr != nil {
		return PresignUploadResponse{}, resErr
	}

	now := p.nowFn().UTC()
	retentionDays := effCfg.RetentionDays
	if retentionDays <= 0 {
		retentionDays = DefaultHostedRetentionDays
	}
	expiresAt := now.Add(time.Duration(retentionDays) * 24 * time.Hour)
	prefix := fmt.Sprintf("tenants/%s/runs/%s/%s/",
		sanitizeSegment(tenantID),
		sanitizeSegment(req.Manifest.RunID),
		sanitizeSegment(req.Manifest.TestID),
	)
	evidenceID := fmt.Sprintf("%s_%s", req.Manifest.RunID, req.Manifest.TestID)

	files := normalizeArtifactFiles(req.Files)
	parts := make([]PresignedUploadPart, 0, len(files))
	relPaths := make([]string, 0, len(files))

	for _, f := range files {
		if !isSafeRelArtifactPath(f.RelPath) {
			return PresignUploadResponse{}, &CloudError{
				Code:       ErrCodeBadRequest,
				HTTPStatus: http.StatusBadRequest,
				Message:    fmt.Sprintf("unsafe artifact path %q", f.RelPath),
			}
		}
		objectKey := prefix + f.RelPath
		uploadURL, headers, pErr := presignObjectPutForConfig(effCfg, objectKey, f.ContentType, now)
		if pErr != nil {
			return PresignUploadResponse{}, pErr
		}
		parts = append(parts, PresignedUploadPart{
			RelPath:     f.RelPath,
			ObjectKey:   objectKey,
			Method:      http.MethodPut,
			UploadURL:   uploadURL,
			ContentType: f.ContentType,
			Headers:     headers,
		})
		relPaths = append(relPaths, f.RelPath)
	}

	rec := EvidenceRecord{
		TenantID:          tenantID,
		EvidenceID:        evidenceID,
		RunID:             req.Manifest.RunID,
		TestID:            req.Manifest.TestID,
		RedactionVerified: true,
		StorageProvider:   strings.ToLower(strings.TrimSpace(effCfg.Provider)),
		Bucket:            effCfg.Bucket,
		ObjectPrefix:      prefix,
		Manifest:          req.Manifest,
		ArtifactPaths:     relPaths,
		Status:            "PENDING_UPLOAD",
		RetentionDays:     retentionDays,
		DataRegion:        pol.Region,
		WORMLocked:        pol.WORMLocked,
		CreatedAt:         now,
		ExpiresAt:         expiresAt,
	}
	saved, err := p.store.PutEvidence(ctx, rec)
	if err != nil {
		return PresignUploadResponse{}, err
	}
	return PresignUploadResponse{
		Evidence:      saved,
		UploadParts:   parts,
		ExpiresAtUTC:  expiresAt.Format(time.RFC3339),
		RetentionDays: retentionDays,
	}, nil
}

// CompleteUpload marks an uploaded Evidence Bundle AVAILABLE.
func (p *ArtifactPipeline) CompleteUpload(ctx context.Context, tenantID, evidenceID string) (EvidenceRecord, error) {
	return p.store.CompleteEvidence(ctx, tenantID, evidenceID, p.nowFn().UTC())
}

// PurgeExpired enforces the 90-day hosted retention limit across tenants by expiring DB rows and deleting objects.
func (p *ArtifactPipeline) PurgeExpired(ctx context.Context, now time.Time) (RetentionPurgeReport, error) {
	if now.IsZero() {
		now = p.nowFn().UTC()
	}
	expired, err := p.store.PurgeExpiredEvidence(ctx, now)
	if err != nil {
		return RetentionPurgeReport{}, err
	}
	rep := RetentionPurgeReport{
		CheckedAtUTC: now.UTC().Format(time.RFC3339),
		PurgedCount:  len(expired),
	}
	for _, rec := range expired {
		rep.PurgedPrefixes = append(rep.PurgedPrefixes, rec.ObjectPrefix)
		if p.objStore != nil {
			if _, dErr := p.objStore.DeletePrefix(ctx, rec.ObjectPrefix); dErr != nil {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("delete prefix %s: %v", rec.ObjectPrefix, dErr))
			}
		}
	}
	return rep, nil
}

func presignObjectPutForConfig(cfg ObjectStorageConfig, objectKey, contentType string, now time.Time) (string, map[string]string, error) {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" && provider != StorageProviderLocal {
		bucket = "assay-evidence"
	}
	headers := map[string]string{}
	if strings.TrimSpace(contentType) != "" {
		headers["Content-Type"] = contentType
	}
	switch provider {
	case StorageProviderS3:
		u, err := PresignS3PutURL(cfg.Endpoint, bucket, cfg.Region, objectKey, cfg.AccessKeyID, cfg.SecretAccessKey, cfg.PresignTTL, now)
		return u, headers, err
	case StorageProviderGCS:
		u, err := PresignGCSPutURL(cfg.Endpoint, bucket, objectKey, cfg.AccessKeyID, cfg.SecretAccessKey, cfg.PresignTTL, now)
		return u, headers, err
	case StorageProviderLocal:
		return "/api/v1/storage/objects/" + cleanObjectKey(objectKey), headers, nil
	default:
		return "", nil, &CloudError{
			Code:       ErrCodeBadRequest,
			HTTPStatus: http.StatusBadRequest,
			Message:    fmt.Sprintf("unsupported storage provider %q (expected s3, gcs, or local)", cfg.Provider),
		}
	}
}

// PresignS3PutURL computes an AWS SigV4 query-string presigned PUT URL using pure Go stdlib HMAC-SHA256.
func PresignS3PutURL(endpoint, bucket, region, objectKey, accessKey, secretKey string, ttl time.Duration, now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ttl <= 0 {
		ttl = DefaultPresignTTL
	}
	if strings.TrimSpace(region) == "" {
		region = "us-east-1"
	}
	if strings.TrimSpace(accessKey) == "" {
		accessKey = "assay-dev-access-key"
	}
	if strings.TrimSpace(secretKey) == "" {
		secretKey = "assay-dev-secret-key"
	}

	keyPath := cleanObjectKey(objectKey)
	baseURL := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	var target *url.URL
	var err error
	if baseURL == "" {
		target, err = url.Parse(fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", bucket, region, escapeS3Path(keyPath)))
	} else {
		target, err = url.Parse(fmt.Sprintf("%s/%s/%s", baseURL, url.PathEscape(bucket), escapeS3Path(keyPath)))
	}
	if err != nil {
		return "", err
	}

	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)

	q := target.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", accessKey+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(ttl.Seconds())))
	q.Set("X-Amz-SignedHeaders", "host")
	canonicalQuery := encodeSortedQuery(q)

	canonicalURI := target.EscapedPath()
	canonicalRequest := strings.Join([]string{
		http.MethodPut,
		canonicalURI,
		canonicalQuery,
		"host:" + target.Host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")

	hashCanonical := sha256Hex([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hashCanonical,
	}, "\n")

	signingKey := awsV4SigningKey(secretKey, dateStamp, region, "s3")
	sig := hmacSHA256Hex(signingKey, []byte(stringToSign))
	target.RawQuery = canonicalQuery + "&X-Amz-Signature=" + sig
	return target.String(), nil
}

// PresignGCSPutURL computes a Google Cloud Storage V4-style signed PUT URL using pure Go stdlib HMAC-SHA256.
func PresignGCSPutURL(endpoint, bucket, objectKey, clientEmail, secretKey string, ttl time.Duration, now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ttl <= 0 {
		ttl = DefaultPresignTTL
	}
	if strings.TrimSpace(clientEmail) == "" {
		clientEmail = "assay-uploader@assay.iam.gserviceaccount.com"
	}
	if strings.TrimSpace(secretKey) == "" {
		secretKey = "assay-gcs-dev-hmac-secret"
	}
	keyPath := cleanObjectKey(objectKey)
	baseURL := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if baseURL == "" {
		baseURL = "https://storage.googleapis.com"
	}
	target, err := url.Parse(fmt.Sprintf("%s/%s/%s", baseURL, url.PathEscape(bucket), escapeS3Path(keyPath)))
	if err != nil {
		return "", err
	}

	googDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	scope := fmt.Sprintf("%s/auto/storage/goog4_request", dateStamp)

	q := target.Query()
	q.Set("X-Goog-Algorithm", "GOOG4-HMAC-SHA256")
	q.Set("X-Goog-Credential", clientEmail+"/"+scope)
	q.Set("X-Goog-Date", googDate)
	q.Set("X-Goog-Expires", strconv.Itoa(int(ttl.Seconds())))
	q.Set("X-Goog-SignedHeaders", "host")
	canonicalQuery := encodeSortedQuery(q)

	canonicalRequest := strings.Join([]string{
		http.MethodPut,
		target.EscapedPath(),
		canonicalQuery,
		"host:" + target.Host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")
	stringToSign := strings.Join([]string{
		"GOOG4-HMAC-SHA256",
		googDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")
	sig := hmacSHA256Hex([]byte(secretKey), []byte(stringToSign))
	target.RawQuery = canonicalQuery + "&X-Goog-Signature=" + sig
	return target.String(), nil
}

// UploadEvidenceBundle validates local redactionVerified=true, requests presigned upload URLs, uploads artifacts, and completes ingestion.
func UploadEvidenceBundle(ctx context.Context, serverURL, bearerToken, bundleDir string, httpClient *http.Client) (EvidenceRecord, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base == "" {
		return EvidenceRecord{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "cloud server URL is required"}
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	manifestPath := filepath.Join(bundleDir, "evidence.manifest.json")
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return EvidenceRecord{}, fmt.Errorf("read manifest %s: %w", manifestPath, err)
	}
	var manifest evidence.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		return EvidenceRecord{}, fmt.Errorf("parse manifest %s: %w", manifestPath, err)
	}
	if !manifest.RedactionSummary.RedactionVerified {
		return EvidenceRecord{}, &CloudError{
			Code:       ErrCodeRedactionRequired,
			HTTPStatus: http.StatusUnprocessableEntity,
			Message:    fmt.Sprintf("refusing local bundle %s: redactionVerified=false (%s)", bundleDir, ErrCodeRedactionRequired),
		}
	}

	var files []ArtifactFileSpec
	fileData := map[string][]byte{}
	err = filepath.WalkDir(bundleDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		rel, rErr := filepath.Rel(bundleDir, p)
		if rErr != nil {
			return rErr
		}
		slashRel := filepath.ToSlash(rel)
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		ct := detectArtifactContentType(slashRel)
		files = append(files, ArtifactFileSpec{
			RelPath:     slashRel,
			ContentType: ct,
			SizeBytes:   int64(len(raw)),
		})
		fileData[slashRel] = raw
		return nil
	})
	if err != nil {
		return EvidenceRecord{}, fmt.Errorf("scan evidence bundle %s: %w", bundleDir, err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].RelPath < files[j].RelPath })

	presignReq := PresignUploadRequest{Manifest: manifest, Files: files}
	var presignResp PresignUploadResponse
	if err := doCloudJSON(ctx, httpClient, http.MethodPost, base+"/api/v1/evidence/presign", bearerToken, presignReq, &presignResp); err != nil {
		return EvidenceRecord{}, err
	}

	for _, part := range presignResp.UploadParts {
		payload := fileData[part.RelPath]
		if payload == nil {
			continue
		}
		uploadURL := part.UploadURL
		if strings.HasPrefix(uploadURL, "/") {
			uploadURL = base + uploadURL
		}
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(payload))
		if rErr != nil {
			return EvidenceRecord{}, rErr
		}
		for hk, hv := range part.Headers {
			req.Header.Set(hk, hv)
		}
		if strings.HasPrefix(part.UploadURL, "/") && bearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		resp, dErr := httpClient.Do(req)
		if dErr != nil {
			return EvidenceRecord{}, fmt.Errorf("upload artifact %s: %w", part.RelPath, dErr)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return EvidenceRecord{}, fmt.Errorf("upload artifact %s returned HTTP %d", part.RelPath, resp.StatusCode)
		}
	}

	var completed EvidenceRecord
	completeURL := fmt.Sprintf("%s/api/v1/evidence/%s/complete", base, url.PathEscape(presignResp.Evidence.EvidenceID))
	if err := doCloudJSON(ctx, httpClient, http.MethodPost, completeURL, bearerToken, map[string]any{}, &completed); err != nil {
		return EvidenceRecord{}, err
	}
	return completed, nil
}

func doCloudJSON(ctx context.Context, client *http.Client, method, endpoint, bearerToken string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var ce CloudError
		if json.Unmarshal(respBytes, &ce) == nil && ce.Code != "" {
			ce.HTTPStatus = resp.StatusCode
			return &ce
		}
		return fmt.Errorf("cloud %s %s returned HTTP %d: %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("parse cloud response from %s: %w", endpoint, err)
		}
	}
	return nil
}

func normalizeArtifactFiles(in []ArtifactFileSpec) []ArtifactFileSpec {
	if len(in) == 0 {
		return []ArtifactFileSpec{{RelPath: "evidence.manifest.json", ContentType: "application/json"}}
	}
	seen := map[string]bool{}
	out := make([]ArtifactFileSpec, 0, len(in)+1)
	for _, f := range in {
		rel := strings.TrimPrefix(filepath.ToSlash(path.Clean(strings.TrimSpace(f.RelPath))), "./")
		if rel == "" || rel == "." || seen[rel] {
			continue
		}
		seen[rel] = true
		ct := strings.TrimSpace(f.ContentType)
		if ct == "" {
			ct = detectArtifactContentType(rel)
		}
		out = append(out, ArtifactFileSpec{RelPath: rel, ContentType: ct, SizeBytes: f.SizeBytes})
	}
	if !seen["evidence.manifest.json"] {
		out = append(out, ArtifactFileSpec{RelPath: "evidence.manifest.json", ContentType: "application/json"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out
}

func detectArtifactContentType(relPath string) string {
	ext := strings.ToLower(path.Ext(relPath))
	switch ext {
	case ".json", ".har":
		return "application/json"
	case ".png":
		return "image/png"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".txt", ".log", ".diff":
		return "text/plain; charset=utf-8"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func isSafeRelArtifactPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || strings.Contains(rel, "\x00") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func cleanObjectKey(key string) string {
	trimmed := strings.TrimLeft(strings.TrimSpace(key), "/")
	if trimmed == "" || strings.Contains(trimmed, "..") || strings.Contains(trimmed, "\\") {
		return ""
	}
	return path.Clean(trimmed)
}

func sanitizeSegment(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "item"
	}
	return out
}

func escapeS3Path(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func encodeSortedQuery(v url.Values) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), v[k]...)
		sort.Strings(vals)
		for _, val := range vals {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(val))
		}
	}
	return strings.Join(parts, "&")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func hmacSHA256Hex(key, data []byte) string {
	return hex.EncodeToString(hmacSHA256(key, data))
}

func awsV4SigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}
