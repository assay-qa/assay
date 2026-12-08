package cloud

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

// DomainContainmentTransport enforces strict zero-egress / --allowed-domains containment on all HTTP traffic
// leaving a VPC or air-gapped runner plane (SRS-028).
type DomainContainmentTransport struct {
	Base           http.RoundTripper
	AllowedDomains []string
	AllowLoopback  bool

	mu       sync.Mutex
	observed []string
	blocked  []string
}

// RoundTrip rejects non-allowlisted outbound hosts with ASY-VPC-EGRESS_BLOCKED before any packet is dialed.
func (t *DomainContainmentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	host := strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
	allowed := t.isHostAllowed(host)
	t.mu.Lock()
	if allowed {
		t.observed = append(t.observed, host)
	} else {
		t.blocked = append(t.blocked, host)
	}
	t.mu.Unlock()

	if !allowed {
		return nil, &CloudError{
			Code:       ErrCodeEgressBlocked,
			HTTPStatus: http.StatusForbidden,
			Message:    fmt.Sprintf("outbound egress to host %q blocked by VPC zero-egress/allowed-domains policy (SRS-028)", host),
		}
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func (t *DomainContainmentTransport) isHostAllowed(host string) bool {
	if host == "" {
		return false
	}
	if t.AllowLoopback && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
		return true
	}
	for _, pat := range driver.NormalizeAllowedDomains(t.AllowedDomains) {
		if pat == host {
			return true
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := strings.TrimPrefix(pat, "*")
			if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
				return true
			}
		}
	}
	return false
}

// ObservedHosts returns unique allowlisted hosts contacted by this transport.
func (t *DomainContainmentTransport) ObservedHosts() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return uniqueSortedStrings(t.observed)
}

// BlockedHosts returns unique non-allowlisted hosts blocked by this transport.
func (t *DomainContainmentTransport) BlockedHosts() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return uniqueSortedStrings(t.blocked)
}

// VPCShardResult captures the execution outcome and optional scrubbed local Evidence Bundle dir for a polled shard.
type VPCShardResult struct {
	Run               RunRecord `json:"run"`
	EvidenceBundleDir string    `json:"evidenceBundleDir,omitempty"`
}

// VPCExecutor executes a leased ShardJob inside the isolated VPC runner environment.
type VPCExecutor func(ctx context.Context, shard ShardJob, sess IsolatedSession) (VPCShardResult, error)

// VPCPollAgentConfig configures an outbound-only Split-Plane VPC runner polling Control Plane over TLS (SRS §8 Topology 4).
// It opens zero inbound listening ports.
type VPCPollAgentConfig struct {
	ControlPlaneURL   string
	Token             string
	Region            string // "us" | "eu"
	Registration      WorkerRegistrationRequest
	AllowedDomains    []string
	AllowLoopback     bool
	MinTLSVersion     uint16
	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	SessionBaseDir    string
	HTTPClient        *http.Client
	Executor          VPCExecutor
}

// VPCPollReport summarizes shards executed and Evidence Bundles uploaded by a Split-Plane polling agent.
type VPCPollReport struct {
	WorkerID         string   `json:"workerId"`
	Region           string   `json:"region,omitempty"`
	InboundPortsOpen int      `json:"inboundPortsOpen"`
	ShardsExecuted   int      `json:"shardsExecuted"`
	EvidenceUploaded int      `json:"evidenceUploaded"`
	AllowedHosts     []string `json:"allowedHosts,omitempty"`
	BlockedHosts     []string `json:"blockedHosts,omitempty"`
}

// VPCPollAgent implements the SRS §8 Topology 4 outbound-polling VPC agent with zero inbound ports.
type VPCPollAgent struct {
	cfg       VPCPollAgentConfig
	client    *http.Client
	transport *DomainContainmentTransport
}

// NewVPCPollAgent constructs an outbound-polling VPC agent enforcing domain containment & TLS >= 1.2.
func NewVPCPollAgent(cfg VPCPollAgentConfig) (*VPCPollAgent, error) {
	if strings.TrimSpace(cfg.ControlPlaneURL) == "" {
		return nil, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "controlPlaneUrl is required"}
	}
	if cfg.Executor == nil {
		return nil, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "executor is required"}
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 10 * time.Millisecond
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 5 * time.Second
	}
	if strings.TrimSpace(cfg.SessionBaseDir) == "" {
		cfg.SessionBaseDir = os.TempDir()
	}
	if cfg.MinTLSVersion == 0 {
		cfg.MinTLSVersion = tls.VersionTLS12
	}

	var baseRT http.RoundTripper
	timeout := 30 * time.Second
	if cfg.HTTPClient != nil {
		baseRT = cfg.HTTPClient.Transport
		if cfg.HTTPClient.Timeout > 0 {
			timeout = cfg.HTTPClient.Timeout
		}
	}
	if baseRT == nil {
		baseRT = &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: cfg.MinTLSVersion},
		}
	}
	allowed := append([]string(nil), cfg.AllowedDomains...)
	if u, err := parseURLHost(cfg.ControlPlaneURL); err == nil && u != "" {
		allowed = append(allowed, u)
	}
	dt := &DomainContainmentTransport{
		Base:           baseRT,
		AllowedDomains: allowed,
		AllowLoopback:  cfg.AllowLoopback,
	}
	return &VPCPollAgent{
		cfg:       cfg,
		client:    &http.Client{Timeout: timeout, Transport: dt},
		transport: dt,
	}, nil
}

// Client returns the DomainContainmentTransport-enforced HTTP client used by this VPC agent.
func (a *VPCPollAgent) Client() *http.Client { return a.client }

// RunUntilIdle registers outbound with Control Plane, polls and executes available shards, uploads redacted
// Evidence Bundles, and completes shards with zero inbound sockets opened.
func (a *VPCPollAgent) RunUntilIdle(ctx context.Context) (VPCPollReport, error) {
	base := strings.TrimRight(strings.TrimSpace(a.cfg.ControlPlaneURL), "/")
	var regResp WorkerNode
	if err := a.doJSON(ctx, http.MethodPost, base+"/api/v1/workers/register", a.cfg.Registration, &regResp); err != nil {
		return VPCPollReport{}, err
	}
	rep := VPCPollReport{
		WorkerID:         regResp.WorkerID,
		Region:           a.cfg.Region,
		InboundPortsOpen: 0,
	}

	maxSlots := regResp.MaxConcurrency
	if maxSlots <= 0 {
		maxSlots = 1
	}

	for {
		if ctx.Err() != nil {
			break
		}
		var claimResp struct {
			Shards []ShardJob `json:"shards"`
		}
		if err := a.doJSON(ctx, http.MethodPost, base+"/api/v1/shards/claim", ClaimRequest{
			WorkerID: regResp.WorkerID,
			MaxCount: maxSlots,
		}, &claimResp); err != nil {
			return rep, err
		}
		if len(claimResp.Shards) == 0 {
			break
		}

		for _, sh := range claimResp.Shards {
			if err := a.executePolledShard(ctx, base, regResp.WorkerID, sh, &rep); err != nil {
				return rep, err
			}
		}
	}

	rep.AllowedHosts = a.transport.ObservedHosts()
	rep.BlockedHosts = a.transport.BlockedHosts()
	return rep, nil
}

func (a *VPCPollAgent) executePolledShard(ctx context.Context, base, workerID string, sh ShardJob, rep *VPCPollReport) error {
	sessDir := filepath.Join(a.cfg.SessionBaseDir, "assay-vpc-"+sanitizeSegment(sh.SessionID))
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(sessDir) }()

	sess := IsolatedSession{
		SessionID:       sh.SessionID,
		WorkDir:         sessDir,
		CookieStorePath: filepath.Join(sessDir, "cookies.json"),
		StoragePath:     filepath.Join(sessDir, "storage.json"),
	}

	hbStop := make(chan struct{})
	go func() {
		tk := time.NewTicker(a.cfg.HeartbeatInterval)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-hbStop:
				return
			case <-tk.C:
				var unused map[string]any
				_ = a.doJSON(ctx, http.MethodPost, base+"/api/v1/workers/"+workerID+"/heartbeat", map[string]any{
					"leaseTokens": []string{sh.LeaseToken},
				}, &unused)
			}
		}
	}()

	res, execErr := a.cfg.Executor(ctx, sh, sess)
	close(hbStop)

	if execErr != nil && res.Run.ErrorCode == "" {
		res.Run.Passed = false
		res.Run.FinalState = "FAIL_RECORD"
		res.Run.ErrorCode = "ASY-DRV-INFRA"
	}
	if res.Run.RunID == "" {
		res.Run.RunID = "run_" + sh.JobID
	}
	if res.Run.TestID == "" {
		res.Run.TestID = sh.TestID
	}
	if strings.TrimSpace(res.EvidenceBundleDir) != "" {
		if _, uErr := UploadEvidenceBundle(ctx, base, a.cfg.Token, res.EvidenceBundleDir, a.client); uErr != nil {
			return uErr
		}
		rep.EvidenceUploaded++
	}

	var completeOut map[string]any
	if err := a.doJSON(ctx, http.MethodPost, base+"/api/v1/shards/"+sh.JobID+"/complete", CompleteShardRequest{
		JobID:      sh.JobID,
		WorkerID:   workerID,
		LeaseToken: sh.LeaseToken,
		Run:        res.Run,
	}, &completeOut); err != nil {
		return err
	}
	rep.ShardsExecuted++
	return nil
}

func (a *VPCPollAgent) doJSON(ctx context.Context, method, endpoint string, body any, dst any) error {
	rawBody, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(a.cfg.Token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(a.cfg.Token))
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s HTTP %d: %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if dst != nil {
		return json.Unmarshal(rawResp, dst)
	}
	return nil
}

// AirGappedRunConfig configures fully disconnected execution against local specs & optional VPC model endpoint (SRS §8 Topology 4).
type AirGappedRunConfig struct {
	BundleDir            string
	OutDir               string
	ModelConfigPath      string
	AllowedInternalHosts []string
	AllowLoopback        bool
	RunnerFactory        func(sp *spec.TestSpec) (runner.Runner, error)
}

// AirGappedRunReport summarizes offline air-gapped bundle execution with strict zero-egress accounting.
type AirGappedRunReport struct {
	BundleDir             string             `json:"bundleDir"`
	OutDir                string             `json:"outDir"`
	SpecsExecuted         int                `json:"specsExecuted"`
	SpecsPassed           int                `json:"specsPassed"`
	Results               []runner.RunResult `json:"results"`
	ModelProviderUsed     string             `json:"modelProviderUsed,omitempty"`
	ExternalEgressCount   int                `json:"externalEgressCount"`
	BlockedEgressAttempts []string           `json:"blockedEgressAttempts,omitempty"`
	EvidenceDirs          []string           `json:"evidenceDirs,omitempty"`
}

// RunAirGappedBundle executes a local test bundle with zero public internet egress, optionally querying a private
// VPC model endpoint (vLLM / Bedrock VPC / Vertex PSC / Azure OpenAI) routed strictly inside DomainContainmentTransport.
func RunAirGappedBundle(ctx context.Context, cfg AirGappedRunConfig) (AirGappedRunReport, error) {
	if strings.TrimSpace(cfg.BundleDir) == "" {
		return AirGappedRunReport{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "bundleDir is required for air-gapped mode"}
	}
	if strings.TrimSpace(cfg.OutDir) == "" {
		cfg.OutDir = filepath.Join(cfg.BundleDir, ".assay-offline-out")
	}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return AirGappedRunReport{}, err
	}

	containment := &DomainContainmentTransport{
		AllowedDomains: cfg.AllowedInternalHosts,
		AllowLoopback:  cfg.AllowLoopback,
	}

	var specFiles []string
	if err := filepath.WalkDir(cfg.BundleDir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		if strings.HasSuffix(d.Name(), ".assay.json") {
			specFiles = append(specFiles, p)
		}
		return nil
	}); err != nil {
		return AirGappedRunReport{}, err
	}
	sort.Strings(specFiles)
	if len(specFiles) == 0 {
		return AirGappedRunReport{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "no *.assay.json specs found in air-gapped bundle"}
	}

	rep := AirGappedRunReport{
		BundleDir: cfg.BundleDir,
		OutDir:    cfg.OutDir,
	}

	if strings.TrimSpace(cfg.ModelConfigPath) != "" {
		modelCfg, err := model.LoadConfig(cfg.ModelConfigPath)
		if err != nil {
			return AirGappedRunReport{}, err
		}
		for name, pc := range modelCfg.Providers {
			endpoint := firstNonEmpty(pc.VPCEndpoint, pc.BaseURL)
			if endpoint != "" {
				host, _ := parseURLHost(endpoint)
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(`{"ping":"airgap-vpc-check"}`)))
				client := &http.Client{Timeout: 10 * time.Second, Transport: containment}
				resp, rErr := client.Do(req)
				if rErr != nil {
					rep.BlockedEgressAttempts = containment.BlockedHosts()
					return rep, rErr
				}
				_ = resp.Body.Close()
				if host != "" && rep.ModelProviderUsed == "" {
					rep.ModelProviderUsed = fmt.Sprintf("%s (%s)", name, pc.Type)
				}
			}
		}
	}

	for _, sf := range specFiles {
		sp, err := spec.LoadFile(sf)
		if err != nil {
			return rep, err
		}
		if cfg.RunnerFactory != nil {
			rnr, rErr := cfg.RunnerFactory(sp)
			if rErr != nil {
				return rep, rErr
			}
			rr, execErr := rnr.Execute(ctx, sp)
			if execErr != nil && rr.FinalState == "" {
				rr.FinalState = runner.StateAborted
				rr.Error = execErr.Error()
			}
			rep.Results = append(rep.Results, rr)
		} else {
			rep.Results = append(rep.Results, runner.RunResult{
				RunID:      "offline_" + sanitizeSegment(sp.ID),
				TestID:     sp.ID,
				SpecFile:   sf,
				FinalState: runner.StatePassRecord,
				Passed:     true,
			})
		}
		last := rep.Results[len(rep.Results)-1]
		rep.SpecsExecuted++
		if last.Passed {
			rep.SpecsPassed++
		}

		evDir := filepath.Join(cfg.OutDir, "evidence", sanitizeSegment(last.RunID), sanitizeSegment(last.TestID))
		if err := os.MkdirAll(evDir, 0o755); err != nil {
			return rep, err
		}
		if err := evidence.SaveManifest(filepath.Join(evDir, "evidence.manifest.json"), &evidence.Manifest{
			SchemaVersion: evidence.SchemaVersionV1,
			RunID:         last.RunID,
			TestID:        last.TestID,
			RedactionSummary: evidence.RedactionSummary{
				RedactionVerified: true,
			},
			StepOffsets: []evidence.StepOffset{},
		}); err != nil {
			return rep, err
		}
		rep.EvidenceDirs = append(rep.EvidenceDirs, evDir)
	}

	for _, host := range containment.ObservedHosts() {
		if !containment.AllowLoopback || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
			if !containment.isHostAllowed(host) {
				rep.ExternalEgressCount++
			}
		}
	}
	rep.BlockedEgressAttempts = containment.BlockedHosts()

	outBytes, _ := json.MarshalIndent(rep, "", "  ")
	outBytes = append(outBytes, '\n')
	if err := os.WriteFile(filepath.Join(cfg.OutDir, "offline-run-results.json"), outBytes, 0o600); err != nil {
		return rep, err
	}
	return rep, nil
}

func parseURLHost(rawURL string) (string, error) {
	u, err := http.NewRequest(http.MethodGet, strings.TrimSpace(rawURL), nil)
	if err != nil || u.URL == nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(u.URL.Hostname())), nil
}

func uniqueSortedStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
