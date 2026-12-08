package cloud

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

func TestEUResidencyPinningWORMRetentionLockAndEarlyDeleteBlock(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	curNow := now
	getNow := func() time.Time { return curNow }

	residency := NewRegionalStorageRouter(map[string]ObjectStorageConfig{
		RegionUS: {Provider: StorageProviderS3, Bucket: "assay-evidence-us", Region: "us-east-1"},
		RegionEU: {Provider: StorageProviderS3, Bucket: "assay-evidence-eu", Region: "eu-central-1"},
	})
	srv, err := NewServer(ServerConfig{
		ResidencyRouter: residency,
		StorageConfig: ObjectStorageConfig{
			Provider: StorageProviderS3,
			Bucket:   "assay-evidence-us",
			Region:   "us-east-1",
		},
		TenantTokens: map[string]TenantIdentity{
			"eu-admin": {TenantID: "tenant-eu", Role: RoleAdmin, Actor: "eu-dpo"},
		},
		RetentionNowFn: getNow,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Cross-region cloudRegion mismatch MUST fail closed with 403 ASY-VPC-RESIDENCY.
	recBad := doCloudReq(t, h, "eu-admin", http.MethodPut, "/api/v1/residency/policy", DataResidencyPolicy{
		Region:            RegionEU,
		CloudRegion:       "us-west-2",
		WORMLocked:        true,
		WORMRetentionDays: 365,
	})
	if recBad.Code != http.StatusForbidden || !strings.Contains(recBad.Body.String(), ErrCodeResidencyViolation) {
		t.Fatalf("expected 403 ASY-VPC-RESIDENCY on US region in EU policy, got %d: %s", recBad.Code, recBad.Body.String())
	}

	// Valid EU residency + 7-year (2555-day) WORM retention lock.
	recGood := doCloudReq(t, h, "eu-admin", http.MethodPut, "/api/v1/residency/policy", DataResidencyPolicy{
		Region:            RegionEU,
		CloudRegion:       "eu-central-1",
		WORMLocked:        true,
		WORMRetentionDays: MaxWORMRetentionDays,
	})
	if recGood.Code != http.StatusOK {
		t.Fatalf("expected 200 setting EU WORM policy, got %d: %s", recGood.Code, recGood.Body.String())
	}

	// Presign Evidence Bundle -> pinned to EU S3 bucket + 2555d expiry + WORM lock!
	recPre := doCloudReq(t, h, "eu-admin", http.MethodPost, "/api/v1/evidence/presign", PresignUploadRequest{
		Manifest: evidence.Manifest{
			SchemaVersion: evidence.SchemaVersionV1,
			RunID:         "run_eu_1",
			TestID:        "tst_eu",
			RedactionSummary: evidence.RedactionSummary{
				RedactionVerified: true,
			},
			StepOffsets: []evidence.StepOffset{},
		},
		Files: []ArtifactFileSpec{{RelPath: "evidence.manifest.json", ContentType: "application/json"}},
	})
	if recPre.Code != http.StatusCreated {
		t.Fatalf("expected 201 presign EU bundle, got %d: %s", recPre.Code, recPre.Body.String())
	}
	var pre PresignUploadResponse
	_ = json.Unmarshal(recPre.Body.Bytes(), &pre)
	if pre.Evidence.Bucket != "assay-evidence-eu" || pre.Evidence.DataRegion != RegionEU || !pre.Evidence.WORMLocked || pre.RetentionDays != MaxWORMRetentionDays {
		t.Fatalf("unexpected EU residency presign metadata: %+v", pre)
	}
	if !strings.Contains(pre.UploadParts[0].UploadURL, "s3.eu-central-1.amazonaws.com") {
		t.Fatalf("expected EU S3 regional endpoint in presigned URL, got %s", pre.UploadParts[0].UploadURL)
	}

	// Early delete after 100 days MUST fail closed with 403 ASY-VPC-WORM_LOCKED.
	curNow = now.Add(100 * 24 * time.Hour)
	recDel := doCloudReq(t, h, "eu-admin", http.MethodDelete, "/api/v1/evidence/run_eu_1_tst_eu", nil)
	if recDel.Code != http.StatusForbidden || !strings.Contains(recDel.Body.String(), ErrCodeWORMLocked) {
		t.Fatalf("expected 403 ASY-VPC-WORM_LOCKED on early delete, got %d: %s", recDel.Code, recDel.Body.String())
	}

	// Purge at 91 days skips 7-year WORM-locked EU bundle; expires only after 2556 days.
	recPurgeEarly := doCloudReq(t, h, "eu-admin", http.MethodPost, "/api/v1/evidence/purge-expired", nil)
	if !strings.Contains(recPurgeEarly.Body.String(), `"purgedCount":0`) {
		t.Fatalf("expected 0 purged while WORM locked, got %s", recPurgeEarly.Body.String())
	}
	curNow = now.Add(2556 * 24 * time.Hour)
	recPurgeExpired := doCloudReq(t, h, "eu-admin", http.MethodPost, "/api/v1/evidence/purge-expired", nil)
	if !strings.Contains(recPurgeExpired.Body.String(), `"purgedCount":1`) {
		t.Fatalf("expected 1 purged after 2555-day WORM expiry, got %s", recPurgeExpired.Body.String())
	}
}

func TestSplitPlaneVPCPollAgentAndAirGappedSmokeSuite(t *testing.T) {
	// 1. Setup Control Plane over loopback TLS/HTTP server with zero inbound ports on VPC agent.
	objRoot := filepath.Join(t.TempDir(), "cloud-eu-objs")
	residency := NewRegionalStorageRouter(map[string]ObjectStorageConfig{
		RegionEU: {
			Provider:  StorageProviderLocal,
			Bucket:    "vpc-eu-bucket",
			Region:    "eu-west-1",
			LocalRoot: objRoot,
		},
	})
	_, _ = residency.SetPolicy(DataResidencyPolicy{
		TenantID:          "ent-vpc",
		Region:            RegionEU,
		CloudRegion:       "eu-west-1",
		WORMLocked:        true,
		WORMRetentionDays: MinWORMRetentionDays,
	})
	srv, err := NewServer(ServerConfig{
		ResidencyRouter: residency,
		StorageConfig: ObjectStorageConfig{
			Provider:  StorageProviderLocal,
			Bucket:    "vpc-eu-bucket",
			Region:    "eu-west-1",
			LocalRoot: objRoot,
		},
		TenantTokens: map[string]TenantIdentity{
			"vpc-agent-tok": {TenantID: "ent-vpc", Role: RoleLead, Actor: "vpc-runner-eu"},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	cpSrv := httptest.NewServer(srv.Handler())
	defer cpSrv.Close()

	// Enqueue 1 web and 1 desktop shard into Control Plane.
	_, err = srv.scheduler.EnqueueBatch("ent-vpc", EnqueueBatchRequest{
		BatchID: "vpc-batch-1",
		SuiteID: "ent-suite",
		Specs: []ShardSpecInput{
			{TestID: "t_web_login", SpecPath: "tests/web_login.assay.json", Driver: "web", TargetOS: "linux", EstimatedDurationMS: 100},
			{TestID: "t_desk_erp", SpecPath: "tests/desk_erp.assay.json", Driver: "desktop", TargetOS: "linux", EstimatedDurationMS: 100},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}

	agent, err := NewVPCPollAgent(VPCPollAgentConfig{
		ControlPlaneURL: cpSrv.URL,
		Token:           "vpc-agent-tok",
		Region:          RegionEU,
		AllowedDomains:  []string{"127.0.0.1"},
		AllowLoopback:   true,
		Registration: WorkerRegistrationRequest{
			WorkerID:       "vpc-eu-1",
			TenantID:       "ent-vpc",
			OS:             "linux",
			Drivers:        []string{"web", "desktop"},
			VCPUs:          4,
			MemoryGB:       8,
			MaxConcurrency: 2,
		},
		Executor: func(_ context.Context, shard ShardJob, sess IsolatedSession) (VPCShardResult, error) {
			bdir := filepath.Join(sess.WorkDir, "bundle")
			_ = os.MkdirAll(bdir, 0o755)
			runID := "run_" + shard.TestID
			_ = os.WriteFile(filepath.Join(bdir, "evidence.manifest.json"), []byte(`{
				"schemaVersion": "evidence.manifest.v1",
				"runId": "`+runID+`",
				"testId": "`+shard.TestID+`",
				"redactionSummary": {"harHeadersScrubbedCount": 1, "screenshotBoxesMaskedCount": 0, "redactionVerified": true},
				"stepOffsets": []
			}`), 0o600)
			return VPCShardResult{
				Run: RunRecord{
					RunID:      runID,
					TestID:     shard.TestID,
					Driver:     shard.Driver,
					FinalState: "PASS_RECORD",
					Passed:     true,
				},
				EvidenceBundleDir: bdir,
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewVPCPollAgent: %v", err)
	}

	// Verify unauthorized external egress from the VPC agent fails closed with ASY-VPC-EGRESS_BLOCKED.
	if _, eErr := agent.Client().Get("https://public-internet.evil.example/exfil"); eErr == nil || !strings.Contains(eErr.Error(), ErrCodeEgressBlocked) {
		t.Fatalf("expected ASY-VPC-EGRESS_BLOCKED on external domain request, got %v", eErr)
	}

	rep, err := agent.RunUntilIdle(context.Background())
	if err != nil {
		t.Fatalf("VPCPollAgent.RunUntilIdle: %v", err)
	}
	if rep.InboundPortsOpen != 0 || rep.ShardsExecuted != 2 || rep.EvidenceUploaded != 2 {
		t.Fatalf("unexpected VPC polling report: %+v", rep)
	}
	if len(rep.BlockedHosts) != 1 || rep.BlockedHosts[0] != "public-internet.evil.example" {
		t.Fatalf("expected blocked external host recorded, got %+v", rep.BlockedHosts)
	}

	// 2. Air-Gapped Bundle Smoke Suite with mock internal vLLM endpoint & zero internet egress.
	mockVLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"airgap-vllm-ok"}`))
	}))
	defer mockVLLM.Close()

	bundleDir := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "offline-out")
	specDoc := spec.TestSpec{
		SchemaVer: spec.SchemaVersionV1,
		ID:        "t_airgap_1",
		Title:     "Air-Gapped Checkout",
		Driver:    "web",
		Steps: []spec.Step{
			{
				ID:           "step_1",
				Order:        1,
				Intent:       "Open internal app",
				DriverTarget: "web",
				Action:       "open",
				Input:        &spec.StepInput{URL: "https://erp.corp.internal"},
			},
		},
	}
	spBytes, _ := json.MarshalIndent(specDoc, "", "  ")
	_ = os.WriteFile(filepath.Join(bundleDir, "smoke.assay.json"), spBytes, 0o600)
	modelCfgPath := filepath.Join(bundleDir, "assay.config.json")
	_ = os.WriteFile(modelCfgPath, []byte(`{
		"schemaVersion": "assay.config.v1",
		"providers": {
			"vpc_vllm": {
				"type": "vllm",
				"model": "qwen2.5-vl-32b",
				"vpcEndpoint": "`+mockVLLM.URL+`"
			}
		},
		"roles": { "ROLE-05": { "primary": "vpc_vllm" } }
	}`), 0o600)

	airRep, err := RunAirGappedBundle(context.Background(), AirGappedRunConfig{
		BundleDir:            bundleDir,
		OutDir:               outDir,
		ModelConfigPath:      modelCfgPath,
		AllowedInternalHosts: []string{"erp.corp.internal"},
		AllowLoopback:        true,
		RunnerFactory: func(sp *spec.TestSpec) (runner.Runner, error) {
			return stubAirGapRunner{}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunAirGappedBundle: %v", err)
	}
	if airRep.SpecsExecuted != 1 || airRep.SpecsPassed != 1 || airRep.ExternalEgressCount != 0 || !strings.Contains(airRep.ModelProviderUsed, "vpc_vllm") {
		t.Fatalf("unexpected air-gapped report: %+v", airRep)
	}
	if _, err := os.Stat(filepath.Join(outDir, "offline-run-results.json")); err != nil {
		t.Fatalf("expected offline-run-results.json written: %v", err)
	}

	// 3. Verify hardened Helm chart templates contain zero-ingress NetworkPolicy, readOnlyRootFilesystem, and --allowed-domains.
	helmRoot := filepath.Join("..", "..", "deploy", "helm", "assay-vpc-runner")
	for _, rel := range []string{
		"Chart.yaml",
		"values.yaml",
		filepath.Join("templates", "deployment.yaml"),
		filepath.Join("templates", "networkpolicy.yaml"),
		filepath.Join("templates", "configmap.yaml"),
	} {
		if _, err := os.Stat(filepath.Join(helmRoot, rel)); err != nil {
			t.Fatalf("expected Helm chart artifact %s: %v", rel, err)
		}
	}
	netpolRaw, _ := os.ReadFile(filepath.Join(helmRoot, "templates", "networkpolicy.yaml"))
	deployRaw, _ := os.ReadFile(filepath.Join(helmRoot, "templates", "deployment.yaml"))
	if !strings.Contains(string(netpolRaw), "kind: NetworkPolicy") || !strings.Contains(string(netpolRaw), "ingress: []") {
		t.Fatalf("Helm NetworkPolicy missing strict ingress: [] zero-inbound lock")
	}
	if !strings.Contains(string(deployRaw), "readOnlyRootFilesystem") || !strings.Contains(string(deployRaw), "--allowed-domains") {
		t.Fatalf("Helm Deployment missing readOnlyRootFilesystem or --allowed-domains containment flag")
	}
}

type stubAirGapRunner struct{}

func (stubAirGapRunner) Execute(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
	return runner.RunResult{
		RunID:      "offline_run_1",
		TestID:     sp.ID,
		FinalState: runner.StatePassRecord,
		Passed:     true,
	}, nil
}
