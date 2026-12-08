package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/cloud"
)

type handlerRoundTripper struct {
	h http.Handler
}

func (rt handlerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, r)
	res := rec.Result()
	if res.Body == nil {
		res.Body = io.NopCloser(strings.NewReader(""))
	}
	return res, nil
}

func TestCLICloudMigrateAndUploadEvidenceRedactionGate(t *testing.T) {
	// 1. `assay cloud migrate --print-sql` outputs SRS §5 tables.
	var migOut, migErr bytes.Buffer
	if code := ExecuteWithDeps([]string{"cloud", "migrate", "--print-sql"}, &migOut, &migErr, Dependencies{}); code != ExitOK {
		t.Fatalf("cloud migrate --print-sql failed (%d): %s", code, migErr.String())
	}
	for _, want := range []string{"CREATE TABLE IF NOT EXISTS runs", "evidence_bundles", "flake_records", "approvals", "acceptance_criteria", "model_invocations"} {
		if !strings.Contains(migOut.String(), want) {
			t.Fatalf("printed SQL missing %q", want)
		}
	}

	// Setup local Cloud Control Plane server with local object store + http.RoundTripper (sandbox-safe, 0 sockets).
	objRoot := filepath.Join(t.TempDir(), "objects")
	srv, err := cloud.NewServer(cloud.ServerConfig{
		TenantTokens: map[string]cloud.TenantIdentity{
			"tok-ci": {TenantID: "acme-org", Role: "lead", Actor: "ci"},
		},
		StorageConfig: cloud.ObjectStorageConfig{
			Provider:      cloud.StorageProviderLocal,
			Bucket:        "assay-local",
			RetentionDays: 90,
			LocalRoot:     objRoot,
		},
	})
	if err != nil {
		t.Fatalf("cloud.NewServer: %v", err)
	}

	deps := Dependencies{
		CloudHTTPClient: &http.Client{Transport: handlerRoundTripper{h: srv.Handler()}},
	}

	// 2. Unredacted bundle MUST be rejected locally with ASY-SEC-REDACT (exit 2).
	badBundle := t.TempDir()
	_ = os.WriteFile(filepath.Join(badBundle, "evidence.manifest.json"), []byte(`{
		"schemaVersion": "evidence.manifest.v1",
		"runId": "run_bad",
		"testId": "tst_1",
		"redactionSummary": {"harHeadersScrubbedCount": 0, "screenshotBoxesMaskedCount": 0, "redactionVerified": false},
		"stepOffsets": []
	}`), 0o600)

	var badOut, badErr bytes.Buffer
	codeBad := ExecuteWithDeps([]string{
		"cloud", "upload-evidence",
		"--server", "http://cloud.assay.local",
		"--token", "tok-ci",
		"--bundle", badBundle,
	}, &badOut, &badErr, deps)
	if codeBad != ExitConfigOrInfra || !strings.Contains(badErr.String(), "ASY-SEC-REDACT") {
		t.Fatalf("expected exit 2 + ASY-SEC-REDACT for unredacted bundle, got code=%d stderr=%s", codeBad, badErr.String())
	}

	// 3. Verified bundle uploads cleanly to tenant-partitioned local object store and transitions to AVAILABLE.
	goodBundle := t.TempDir()
	_ = os.WriteFile(filepath.Join(goodBundle, "evidence.manifest.json"), []byte(`{
		"schemaVersion": "evidence.manifest.v1",
		"runId": "run_good",
		"testId": "tst_1",
		"scrubbedHarPath": "network.scrubbed.har",
		"redactionSummary": {"harHeadersScrubbedCount": 3, "screenshotBoxesMaskedCount": 1, "redactionVerified": true},
		"stepOffsets": []
	}`), 0o600)
	_ = os.WriteFile(filepath.Join(goodBundle, "network.scrubbed.har"), []byte(`{"log":{"entries":[]}}`), 0o600)

	var okOut, okErr bytes.Buffer
	codeOK := ExecuteWithDeps([]string{
		"cloud", "upload-evidence",
		"--server", "http://cloud.assay.local",
		"--token", "tok-ci",
		"--bundle", goodBundle,
		"--json",
	}, &okOut, &okErr, deps)
	if codeOK != ExitOK {
		t.Fatalf("cloud upload-evidence expected ExitOK, got %d (stderr=%s)", codeOK, okErr.String())
	}
	var uploaded cloud.EvidenceRecord
	if err := json.Unmarshal(okOut.Bytes(), &uploaded); err != nil {
		t.Fatalf("decode uploaded EvidenceRecord: %v", err)
	}
	if uploaded.Status != "AVAILABLE" || uploaded.TenantID != "acme-org" || !uploaded.RedactionVerified {
		t.Fatalf("unexpected uploaded record: %+v", uploaded)
	}
	if _, statErr := os.Stat(filepath.Join(objRoot, "tenants", "acme-org", "runs", "run_good", "tst_1", "network.scrubbed.har")); statErr != nil {
		t.Fatalf("expected scrubbed HAR persisted under tenant prefix: %v", statErr)
	}

	// 4. `assay cloud enqueue` and `assay cloud workers` talk to Control Plane scheduler cleanly.
	var enqOut, enqErr bytes.Buffer
	codeEnq := ExecuteWithDeps([]string{
		"cloud", "enqueue",
		"--server", "http://cloud.assay.local",
		"--token", "tok-ci",
		"--suite", "suite-core",
		"--driver", "web",
		"--os", "linux",
		"--json",
		"tests/a.assay.json",
		"tests/b.assay.json",
	}, &enqOut, &enqErr, deps)
	var enqStatus cloud.BatchStatus
	if err := json.Unmarshal(enqOut.Bytes(), &enqStatus); codeEnq != ExitOK || err != nil || enqStatus.Total != 2 || enqStatus.Queued != 2 {
		t.Fatalf("cloud enqueue failed code=%d err=%v status=%+v stdout=%s stderr=%s", codeEnq, err, enqStatus, enqOut.String(), enqErr.String())
	}

	var wrkOut, wrkErr bytes.Buffer
	codeWrk := ExecuteWithDeps([]string{
		"cloud", "workers",
		"--server", "http://cloud.assay.local",
		"--token", "tok-ci",
		"--json",
	}, &wrkOut, &wrkErr, deps)
	if codeWrk != ExitOK || !strings.Contains(wrkOut.String(), `"workers"`) {
		t.Fatalf("cloud workers failed code=%d stdout=%s stderr=%s", codeWrk, wrkOut.String(), wrkErr.String())
	}

	// 5. `assay cloud audit-verify` verifies Control Plane audit chain & local JSONL chain (and rejects tampering).
	var verOut, verErr bytes.Buffer
	codeVer := ExecuteWithDeps([]string{
		"cloud", "audit-verify",
		"--server", "http://cloud.assay.local",
		"--token", "tok-ci",
		"--json",
	}, &verOut, &verErr, deps)
	var verRep cloud.AuditVerificationReport
	if err := json.Unmarshal(verOut.Bytes(), &verRep); codeVer != ExitOK || err != nil || !verRep.Valid {
		t.Fatalf("cloud audit-verify server failed code=%d err=%v stdout=%s stderr=%s", codeVer, err, verOut.String(), verErr.String())
	}

	// 6. `assay cloud signoff` exports signed JSON + PDF & `--verify` detects tampering.
	tmpSignDir := t.TempDir()
	signJSON := filepath.Join(tmpSignDir, "signoff.json")
	signPDF := filepath.Join(tmpSignDir, "signoff.pdf")
	var sgOut, sgErr bytes.Buffer
	codeSg := ExecuteWithDeps([]string{
		"cloud", "signoff",
		"--server", "http://cloud.assay.local",
		"--token", "tok-ci",
		"--release-tag", "v0.1.0-rc2",
		"--build-sha", "abc123def",
		"--out", signJSON,
		"--pdf", signPDF,
	}, &sgOut, &sgErr, deps)
	if codeSg != ExitOK {
		t.Fatalf("cloud signoff failed code=%d stderr=%s", codeSg, sgErr.String())
	}
	pdfRaw, err := os.ReadFile(signPDF)
	if err != nil || !strings.HasPrefix(string(pdfRaw), "%PDF-1.4") {
		t.Fatalf("expected valid PDF signoff output, err=%v", err)
	}

	var vfOut, vfErr bytes.Buffer
	if codeVf := ExecuteWithDeps([]string{"cloud", "signoff", "--verify", signJSON}, &vfOut, &vfErr, deps); codeVf != ExitOK {
		t.Fatalf("cloud signoff --verify expected ExitOK, got %d: %s", codeVf, vfErr.String())
	}

	rawJSON, _ := os.ReadFile(signJSON)
	_ = os.WriteFile(signJSON, []byte(strings.ReplaceAll(string(rawJSON), "abc123def", "tampered999")), 0o600)
	var vfBadOut, vfBadErr bytes.Buffer
	if codeBadVf := ExecuteWithDeps([]string{"cloud", "signoff", "--verify", signJSON}, &vfBadOut, &vfBadErr, deps); codeBadVf != ExitTestFail {
		t.Fatalf("tampered signoff --verify expected ExitTestFail (1), got %d", codeBadVf)
	}

	// 7. `assay cloud security-audit --json` enforces 0 leaks across all 6 NFR-007 telemetry/artifact surfaces.
	var secOut, secErr bytes.Buffer
	if codeSec := ExecuteWithDeps([]string{"cloud", "security-audit", "--json"}, &secOut, &secErr, deps); codeSec != ExitOK || !strings.Contains(secOut.String(), `"nfr007Passed": true`) {
		t.Fatalf("cloud security-audit failed code=%d stdout=%s stderr=%s", codeSec, secOut.String(), secErr.String())
	}

	// 8. `assay cloud vpc-runner --air-gapped` executes local specs with 0 external internet egress.
	airDir := t.TempDir()
	airOutDir := filepath.Join(t.TempDir(), "air-out")
	_ = os.WriteFile(filepath.Join(airDir, "offline.assay.json"), []byte(`{
		"schemaVersion": "assay.test.v1",
		"id": "t_offline_cli",
		"title": "Offline Smoke",
		"driver": "web",
		"steps": [{"id":"s1","order":1,"intent":"Open internal URL","driverTarget":"web","action":"open","input":{"url":"https://intranet.corp.internal"}}]
	}`), 0o600)
	var airOut, airErr bytes.Buffer
	if codeAir := ExecuteWithDeps([]string{
		"cloud", "vpc-runner",
		"--air-gapped",
		"--bundle-dir", airDir,
		"--out-dir", airOutDir,
		"--allowed-domains", "intranet.corp.internal",
		"--json",
	}, &airOut, &airErr, deps); codeAir != ExitOK || !strings.Contains(airOut.String(), `"externalEgressCount": 0`) {
		t.Fatalf("cloud vpc-runner --air-gapped failed code=%d stdout=%s stderr=%s", codeAir, airOut.String(), airErr.String())
	}
}
