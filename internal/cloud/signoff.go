package cloud

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/heal"
)

const ReleaseSignOffSchemaV1 = "assay.release.signoff.v1"

// ReleaseSignOffRequest configures generation of a signed Release Sign-Off pack (PRD-023, SRS-027).
type ReleaseSignOffRequest struct {
	ReleaseTag string `json:"releaseTag"`
	BuildSHA   string `json:"buildSha"`
	SuiteID    string `json:"suiteId,omitempty"`
}

// ReleaseACSummary summarizes acceptance criteria matrix coverage for release sign-off.
type ReleaseACSummary struct {
	TotalACs        int     `json:"totalAcs"`
	CoveredPassing  int     `json:"coveredPassing"`
	CoveredFailing  int     `json:"coveredFailing"`
	Quarantined     int     `json:"quarantined"`
	Partial         int     `json:"partial"`
	Uncovered       int     `json:"uncovered"`
	CoveragePct     float64 `json:"coveragePct"`
}

// ReleaseRunSummary summarizes run verdicts included in the release sign-off pack.
type ReleaseRunSummary struct {
	TotalRuns  int      `json:"totalRuns"`
	PassedRuns int      `json:"passedRuns"`
	FailedRuns int      `json:"failedRuns"`
	FlakyRuns  int      `json:"flakyRuns"`
	BuildSHAs  []string `json:"buildShas,omitempty"`
}

// ReleaseAuditProof captures tamper-evident audit hash-chain head state embedded in the sign-off.
type ReleaseAuditProof struct {
	ChainValid       bool   `json:"chainValid"`
	TotalAuditEvents int    `json:"totalAuditEvents"`
	HeadSeq          uint64 `json:"headSeq"`
	HeadHash         string `json:"headHash"`
}

// ReleaseSignOffSignature carries the Ed25519 signature over ContentSHA256.
type ReleaseSignOffSignature struct {
	Algorithm    string `json:"algorithm"`
	KeyID        string `json:"keyId"`
	PublicKeyB64 string `json:"publicKeyB64"`
	SignatureB64 string `json:"signatureB64"`
}

// ReleaseSignOffPack bundles AC proof, run verdicts, Lead expectation approvals, build digest,
// audit chain proof, and an Ed25519 cryptographic signature (PRD-023, SRS-027).
type ReleaseSignOffPack struct {
	SchemaVersion        string                      `json:"schemaVersion"`
	SignOffID            string                      `json:"signOffId"`
	TenantID             string                      `json:"tenantId"`
	SuiteID              string                      `json:"suiteId,omitempty"`
	ReleaseTag           string                      `json:"releaseTag"`
	BuildSHA             string                      `json:"buildSha"`
	GeneratedAtUTC       string                      `json:"generatedAtUtc"`
	SignedByActor        string                      `json:"signedByActor"`
	SignedByRole         string                      `json:"signedByRole"`
	ACSummary            ReleaseACSummary            `json:"acSummary"`
	AcceptanceCriteria   []AcceptanceCriterionRecord `json:"acceptanceCriteria,omitempty"`
	RunSummary           ReleaseRunSummary           `json:"runSummary"`
	Runs                 []RunRecord                 `json:"runs,omitempty"`
	ExpectationApprovals []ApprovalRecord            `json:"expectationApprovals,omitempty"`
	AuditProof           ReleaseAuditProof           `json:"auditProof"`
	ContentSHA256        string                      `json:"contentSha256"`
	Signature            ReleaseSignOffSignature     `json:"signature"`
}

// SignOffService generates and cryptographically signs Release Sign-Off packs using Ed25519.
type SignOffService struct {
	keyID   string
	privKey ed25519.PrivateKey
	pubKey  ed25519.PublicKey
	nowFn   func() time.Time
}

// NewSignOffService constructs a SignOffService with an Ed25519 signing keypair (generating one when nil).
func NewSignOffService(keyID string, privKey ed25519.PrivateKey, nowFn func() time.Time) (*SignOffService, error) {
	var pub ed25519.PublicKey
	if len(privKey) == 0 {
		p, s, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("generate Ed25519 signoff key: %w", err)
		}
		pub = p
		privKey = s
	} else {
		if len(privKey) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("invalid Ed25519 private key length %d", len(privKey))
		}
		pub = privKey.Public().(ed25519.PublicKey)
	}
	if strings.TrimSpace(keyID) == "" {
		sum := sha256.Sum256(pub)
		keyID = "assay-signoff-" + hex.EncodeToString(sum[:4])
	}
	return &SignOffService{
		keyID:   keyID,
		privKey: privKey,
		pubKey:  pub,
		nowFn:   nowFn,
	}, nil
}

// GeneratePack compiles AC coverage, runs, Lead expectation approvals, audit proof, and signs the pack.
func (s *SignOffService) GeneratePack(
	ctx context.Context,
	store Store,
	audit *AuditLogger,
	ident TenantIdentity,
	req ReleaseSignOffRequest,
) (ReleaseSignOffPack, error) {
	if strings.TrimSpace(req.ReleaseTag) == "" || strings.TrimSpace(req.BuildSHA) == "" {
		return ReleaseSignOffPack{}, &CloudError{
			Code:       ErrCodeBadRequest,
			HTTPStatus: http.StatusBadRequest,
			Message:    "releaseTag and buildSha are required for Release Sign-Off export",
		}
	}
	now := time.Now().UTC()
	if s.nowFn != nil {
		now = s.nowFn().UTC()
	}

	acs, err := store.ListAcceptanceCriteria(ctx, ident.TenantID, req.SuiteID)
	if err != nil {
		return ReleaseSignOffPack{}, err
	}
	runs, err := store.ListRuns(ctx, ident.TenantID, "", 0)
	if err != nil {
		return ReleaseSignOffPack{}, err
	}
	approvals, err := store.ListApprovals(ctx, ident.TenantID, "")
	if err != nil {
		return ReleaseSignOffPack{}, err
	}

	acSummary := ReleaseACSummary{TotalACs: len(acs)}
	for _, ac := range acs {
		switch strings.ToUpper(strings.TrimSpace(ac.Status)) {
		case "COVERED_PASSING":
			acSummary.CoveredPassing++
		case "COVERED_FAILING":
			acSummary.CoveredFailing++
		case "COVERED_FLAKY_QUARANTINED":
			acSummary.Quarantined++
		case "PARTIAL":
			acSummary.Partial++
		default:
			acSummary.Uncovered++
		}
	}
	if acSummary.TotalACs > 0 {
		acSummary.CoveragePct = (float64(acSummary.CoveredPassing) / float64(acSummary.TotalACs)) * 100
	}

	var filteredRuns []RunRecord
	shaSet := make(map[string]bool)
	shaSet[strings.TrimSpace(req.BuildSHA)] = true
	runSummary := ReleaseRunSummary{}
	for _, r := range runs {
		if strings.TrimSpace(req.SuiteID) != "" && r.SuiteID != strings.TrimSpace(req.SuiteID) {
			continue
		}
		filteredRuns = append(filteredRuns, r)
		runSummary.TotalRuns++
		if r.Passed {
			runSummary.PassedRuns++
		} else {
			runSummary.FailedRuns++
		}
		if r.FlakyPass {
			runSummary.FlakyRuns++
		}
		if strings.TrimSpace(r.BuildSHA) != "" {
			shaSet[strings.TrimSpace(r.BuildSHA)] = true
		}
	}
	for sha := range shaSet {
		runSummary.BuildSHAs = append(runSummary.BuildSHAs, sha)
	}
	sort.Strings(runSummary.BuildSHAs)

	var expApprovals []ApprovalRecord
	for _, a := range approvals {
		if a.RequiresLeadApproval || a.PatchType == heal.PatchExpectationChange {
			expApprovals = append(expApprovals, a)
		}
	}

	auditProof := ReleaseAuditProof{ChainValid: true, HeadHash: GenesisAuditHash}
	if audit != nil {
		ver, vErr := audit.Verify(ctx)
		if vErr != nil {
			auditProof.ChainValid = false
		} else {
			auditProof.ChainValid = ver.Valid
			auditProof.TotalAuditEvents = ver.CheckedCount
			auditProof.HeadSeq = ver.HeadSeq
			auditProof.HeadHash = ver.HeadHash
		}
	}

	normRole, _ := NormalizeRole(ident.Role)
	pack := ReleaseSignOffPack{
		SchemaVersion:        ReleaseSignOffSchemaV1,
		SignOffID:            "signoff_" + randomHex(8),
		TenantID:             ident.TenantID,
		SuiteID:              strings.TrimSpace(req.SuiteID),
		ReleaseTag:           strings.TrimSpace(req.ReleaseTag),
		BuildSHA:             strings.TrimSpace(req.BuildSHA),
		GeneratedAtUTC:       now.Format(time.RFC3339),
		SignedByActor:        firstNonEmpty(ident.Actor, ident.Email, ident.UserID, normRole),
		SignedByRole:         normRole,
		ACSummary:            acSummary,
		AcceptanceCriteria:   acs,
		RunSummary:           runSummary,
		Runs:                 filteredRuns,
		ExpectationApprovals: expApprovals,
		AuditProof:           auditProof,
	}

	contentDigest, err := computeSignOffCanonicalDigest(pack)
	if err != nil {
		return ReleaseSignOffPack{}, err
	}
	pack.ContentSHA256 = contentDigest
	sig := ed25519.Sign(s.privKey, []byte(contentDigest))
	pack.Signature = ReleaseSignOffSignature{
		Algorithm:    "Ed25519",
		KeyID:        s.keyID,
		PublicKeyB64: base64.StdEncoding.EncodeToString(s.pubKey),
		SignatureB64: base64.StdEncoding.EncodeToString(sig),
	}

	if audit != nil {
		if _, aErr := audit.Record(ctx, AuditEvent{
			TenantID:     ident.TenantID,
			Actor:        pack.SignedByActor,
			ActorRole:    pack.SignedByRole,
			Action:       "RELEASE_SIGNOFF_EXPORTED",
			ResourceType: "release_signoff",
			ResourceID:   pack.SignOffID,
			Outcome:      "ALLOWED",
			Metadata: map[string]any{
				"releaseTag":    pack.ReleaseTag,
				"buildSha":      pack.BuildSHA,
				"contentSha256": pack.ContentSHA256,
				"coveragePct":   pack.ACSummary.CoveragePct,
			},
			RecordedAt: now,
		}); aErr != nil {
			return ReleaseSignOffPack{}, aErr
		}
	}

	return pack, nil
}

// VerifyReleaseSignOffPack recomputes the canonical SHA-256 digest and verifies the Ed25519 signature.
func VerifyReleaseSignOffPack(pack ReleaseSignOffPack) (bool, error) {
	if pack.SchemaVersion != ReleaseSignOffSchemaV1 {
		return false, fmt.Errorf("unexpected schemaVersion %q", pack.SchemaVersion)
	}
	if !strings.EqualFold(pack.Signature.Algorithm, "Ed25519") {
		return false, fmt.Errorf("unsupported sign-off signature algorithm %q", pack.Signature.Algorithm)
	}
	pubBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pack.Signature.PublicKeyB64))
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return false, fmt.Errorf("invalid publicKeyB64")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pack.Signature.SignatureB64))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return false, fmt.Errorf("invalid signatureB64")
	}
	digest, err := computeSignOffCanonicalDigest(pack)
	if err != nil {
		return false, err
	}
	if digest != strings.TrimSpace(pack.ContentSHA256) {
		return false, fmt.Errorf("contentSha256 mismatch (computed=%s stored=%s)", digest, pack.ContentSHA256)
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), []byte(digest), sigBytes) {
		return false, fmt.Errorf("Ed25519 signature verification failed")
	}
	return true, nil
}

func computeSignOffCanonicalDigest(pack ReleaseSignOffPack) (string, error) {
	unsigned := pack
	unsigned.ContentSHA256 = ""
	unsigned.Signature = ReleaseSignOffSignature{}
	raw, err := json.Marshal(unsigned)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// RenderReleaseSignOffPDF generates a deterministic, valid PDF 1.4 Release Sign-Off document in pure Go.
func RenderReleaseSignOffPDF(pack ReleaseSignOffPack) []byte {
	lines := []string{
		"ASSAY ENTERPRISE RELEASE SIGN-OFF PACK",
		fmt.Sprintf("Release Tag: %s   Build SHA: %s", pack.ReleaseTag, pack.BuildSHA),
		fmt.Sprintf("Sign-Off ID: %s   Tenant: %s   Generated: %s", pack.SignOffID, pack.TenantID, pack.GeneratedAtUTC),
		fmt.Sprintf("Signed By: %s (%s)", pack.SignedByActor, pack.SignedByRole),
		"",
		fmt.Sprintf("AC COVERAGE MATRIX: %.1f%% (%d/%d passing, %d failing, %d quarantined, %d uncovered)",
			pack.ACSummary.CoveragePct, pack.ACSummary.CoveredPassing, pack.ACSummary.TotalACs,
			pack.ACSummary.CoveredFailing, pack.ACSummary.Quarantined, pack.ACSummary.Uncovered),
	}
	for _, ac := range pack.AcceptanceCriteria {
		lines = append(lines, fmt.Sprintf("  - [%s] %s: %s", ac.Status, ac.ACID, truncatePDFText(ac.Title, 64)))
	}
	lines = append(lines,
		"",
		fmt.Sprintf("RUN SUMMARY: total=%d passed=%d failed=%d flaky=%d",
			pack.RunSummary.TotalRuns, pack.RunSummary.PassedRuns, pack.RunSummary.FailedRuns, pack.RunSummary.FlakyRuns),
		fmt.Sprintf("EXPECTATION APPROVALS (QA LEAD GATE): %d", len(pack.ExpectationApprovals)),
	)
	for _, apr := range pack.ExpectationApprovals {
		lines = append(lines, fmt.Sprintf("  - [%s] %s (%s) approver=%s (%s) reason=%s",
			apr.Status, apr.ApprovalID, apr.PatchType, firstNonEmpty(apr.ApprovedByActor, "-"),
			firstNonEmpty(apr.ApprovedByRole, "-"), truncatePDFText(apr.AuditReason, 42)))
	}
	lines = append(lines,
		"",
		fmt.Sprintf("AUDIT LOG PROOF: valid=%t events=%d headSeq=%d", pack.AuditProof.ChainValid, pack.AuditProof.TotalAuditEvents, pack.AuditProof.HeadSeq),
		fmt.Sprintf("AUDIT HEAD HASH: %s", pack.AuditProof.HeadHash),
		fmt.Sprintf("CONTENT SHA256:  %s", pack.ContentSHA256),
		fmt.Sprintf("SIGNATURE (%s/%s): %s", pack.Signature.Algorithm, pack.Signature.KeyID, truncatePDFText(pack.Signature.SignatureB64, 56)),
	)

	var stream bytes.Buffer
	stream.WriteString("BT\n/F1 10 Tf\n14 TL\n48 756 Td\n")
	for i, line := range lines {
		if i > 0 {
			stream.WriteString("T*\n")
		}
		if i > 48 {
			stream.WriteString("(... truncated; inspect JSON sign-off pack for complete list ...) Tj\n")
			break
		}
		stream.WriteString("(")
		stream.WriteString(escapePDFString(line))
		stream.WriteString(") Tj\n")
	}
	stream.WriteString("ET\n")

	contentBytes := stream.Bytes()
	objs := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Courier >>\nendobj\n",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(contentBytes), contentBytes),
	}

	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 0, len(objs))
	for _, obj := range objs {
		offsets = append(offsets, pdf.Len())
		pdf.WriteString(obj)
	}
	xrefOffset := pdf.Len()
	pdf.WriteString(fmt.Sprintf("xref\n0 %d\n", len(objs)+1))
	pdf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		pdf.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	pdf.WriteString(fmt.Sprintf("trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xrefOffset))
	return pdf.Bytes()
}

func escapePDFString(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`,
		`(`, `\(`,
		`)`, `\)`,
		"\r", " ",
		"\n", " ",
	)
	return r.Replace(s)
}

func truncatePDFText(s string, maxLen int) string {
	t := strings.TrimSpace(s)
	if len(t) <= maxLen {
		return t
	}
	if maxLen <= 3 {
		return t[:maxLen]
	}
	return t[:maxLen-3] + "..."
}
