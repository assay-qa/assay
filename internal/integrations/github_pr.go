package integrations

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/heal"
	"github.com/assay-qa/assay/internal/model"
)

const (
	// DefaultGitHubAPIBaseURL is the canonical GitHub REST API v3 endpoint.
	DefaultGitHubAPIBaseURL = "https://api.github.com"
	// DefaultGitHubBaseBranch is the fallback base branch when opening Heal PRs.
	DefaultGitHubBaseBranch = "main"
	// ErrCodeGitHubPR indicates a GitHub API failure when opening a Heal Pull Request.
	ErrCodeGitHubPR = "ASY-INT-ERR"
)

// GitHubPRConfig configures 1-click GitHub Pull Request creation for verified Heal patches (PRD-012, PRD §10).
type GitHubPRConfig struct {
	APIBaseURL string `json:"apiBaseUrl,omitempty"`
	Token      string `json:"-"`
	Repo       string `json:"repo,omitempty"`
	BaseBranch string `json:"baseBranch,omitempty"`
}

// HealPRRequest supplies an approved, Dry-Run verified HealDraft and patched spec bytes for PR creation.
type HealPRRequest struct {
	Draft                 heal.HealDraft
	PatchedSpecJSON       []byte
	RepoFilePath          string
	ApproverRole          string
	AuditReason           string
	BranchName            string
	BaseBranch            string
	EvidenceArtifactPaths []string
	DryRun                bool
}

// HealPRResult reports the created GitHub Pull Request metadata or dry-run preview.
type HealPRResult struct {
	Created    bool   `json:"created"`
	DryRun     bool   `json:"dryRun"`
	Repo       string `json:"repo"`
	BaseBranch string `json:"baseBranch"`
	BranchName string `json:"branchName"`
	CommitSHA  string `json:"commitSha,omitempty"`
	PRNumber   int    `json:"prNumber,omitempty"`
	PRURL      string `json:"prUrl,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body"`
}

// GitHubPRClient creates fix branches, commits verified healed specs, and opens GitHub Pull Requests.
type GitHubPRClient struct {
	cfg        GitHubPRConfig
	httpClient *http.Client
}

// LoadGitHubPRConfigFromEnv reads GitHub PR credentials, repository, and base branch from env and git remote.
func LoadGitHubPRConfigFromEnv(workDir string, tokenEnvOverride string) GitHubPRConfig {
	token := ""
	if envName := strings.TrimSpace(tokenEnvOverride); envName != "" {
		token = strings.TrimSpace(os.Getenv(envName))
	}
	if token == "" {
		for _, k := range []string{"ASSAY_GITHUB_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				token = v
				break
			}
		}
	}

	apiBase := firstNonEmptyString(os.Getenv("ASSAY_GITHUB_API_URL"), os.Getenv("GITHUB_API_URL"), DefaultGitHubAPIBaseURL)
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")

	repo := firstNonEmptyString(os.Getenv("ASSAY_GITHUB_REPO"), os.Getenv("GITHUB_REPOSITORY"))
	if repo == "" && strings.TrimSpace(workDir) != "" {
		repo = DetectGitHubRepoFromRemote(workDir)
	}

	baseBranch := firstNonEmptyString(os.Getenv("ASSAY_GITHUB_BASE_BRANCH"), DefaultGitHubBaseBranch)
	return GitHubPRConfig{
		APIBaseURL: apiBase,
		Token:      token,
		Repo:       repo,
		BaseBranch: baseBranch,
	}
}

// MergeGitHubIntegration overlays non-empty fields from assay.config.json integrations.github onto base.
func MergeGitHubIntegration(base GitHubPRConfig, cfg *model.GitHubIntegrationConfig) GitHubPRConfig {
	if cfg == nil {
		return base
	}
	if strings.TrimSpace(cfg.APIBaseURL) != "" {
		base.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	}
	if strings.TrimSpace(cfg.TokenEnv) != "" {
		if tok := strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.TokenEnv))); tok != "" {
			base.Token = tok
		}
	}
	if strings.TrimSpace(cfg.Repo) != "" {
		base.Repo = strings.TrimSpace(cfg.Repo)
	}
	if strings.TrimSpace(cfg.BaseBranch) != "" {
		base.BaseBranch = strings.TrimSpace(cfg.BaseBranch)
	}
	return base
}

// ParseGitHubRemoteURL extracts "owner/repo" from SSH or HTTPS GitHub remote URLs.
func ParseGitHubRemoteURL(remote string) string {
	trimmed := strings.TrimSpace(remote)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "git@") {
		colon := strings.IndexByte(trimmed, ':')
		if colon < 0 {
			return ""
		}
		host := strings.ToLower(strings.TrimPrefix(trimmed[:colon], "git@"))
		if host != "github.com" {
			return ""
		}
		return cleanOwnerRepo(trimmed[colon+1:])
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if strings.ToLower(u.Hostname()) != "github.com" {
		return ""
	}
	return cleanOwnerRepo(u.Path)
}

func cleanOwnerRepo(path string) string {
	trimmed := strings.Trim(strings.TrimSpace(path), "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// DetectGitHubRepoFromRemote inspects `git -C <workDir> remote get-url origin` cleanly without failing if unavailable.
func DetectGitHubRepoFromRemote(workDir string) string {
	dir := strings.TrimSpace(workDir)
	if dir == "" {
		dir = "."
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return ParseGitHubRemoteURL(string(out))
}

// CollectEvidenceCropPaths gathers existing scrubbed PNG screenshot/crop paths inside bundleDir.
func CollectEvidenceCropPaths(bundleDir, failingStepID string) []string {
	dir := strings.TrimSpace(bundleDir)
	if dir == "" {
		return nil
	}
	stepDirName := strings.TrimSpace(failingStepID)
	if stepDirName == "" {
		return nil
	}

	stepRel := filepath.ToSlash(filepath.Join("steps", stepDirName))
	candidates := []string{
		stepRel + "/screenshot-fail.png",
		stepRel + "/screenshot-before.png",
		stepRel + "/screenshot-after.png",
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "steps", stepDirName)); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if strings.HasPrefix(name, "crop-") && strings.HasSuffix(strings.ToLower(name), ".png") {
				candidates = append(candidates, stepRel+"/"+name)
			}
		}
	}

	seen := map[string]bool{}
	var found []string
	for _, rel := range candidates {
		if seen[rel] {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil {
			seen[rel] = true
			found = append(found, rel)
		}
	}
	sort.Strings(found)
	return found
}

// NewGitHubPRClient constructs a GitHubPRClient with stdlib HTTP defaults.
func NewGitHubPRClient(cfg GitHubPRConfig, httpClient *http.Client) *GitHubPRClient {
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = DefaultGitHubAPIBaseURL
	} else {
		cfg.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	}
	if strings.TrimSpace(cfg.BaseBranch) == "" {
		cfg.BaseBranch = DefaultGitHubBaseBranch
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &GitHubPRClient{cfg: cfg, httpClient: httpClient}
}

// CreateHealPR enforces ADR-007 Lead Gate and $0-LLM Dry-Run proof, then creates a branch, commits, and opens a PR.
func (c *GitHubPRClient) CreateHealPR(ctx context.Context, req HealPRRequest) (HealPRResult, error) {
	if c == nil {
		return HealPRResult{}, &ConfigError{Code: ErrCodeConfig, Message: "github PR client is nil"}
	}
	if req.Draft.Proposal == nil {
		return HealPRResult{}, fmt.Errorf("heal proposal is required before opening a Heal PR")
	}

	risk := heal.ClassifyPatchRisk(req.Draft.Proposal.JSONPatchOps, req.Draft.Proposal.PatchType, nil, nil)
	if req.Draft.Risk != nil && (req.Draft.Risk.RequiresLeadApproval || req.Draft.Risk.EffectivePatchType == heal.PatchExpectationChange) {
		risk = *req.Draft.Risk
	} else if req.Draft.Proposal.RequiresLeadApproval {
		risk.RequiresLeadApproval = true
		risk.EffectivePatchType = heal.PatchExpectationChange
		risk.RequiredRole = heal.ApproverLead
	}

	approverRole := strings.TrimSpace(req.ApproverRole)
	if approverRole == "" && req.Draft.Approval != nil {
		approverRole = req.Draft.Approval.ApprovedByRole
	}
	auditReason := strings.TrimSpace(req.AuditReason)
	if auditReason == "" && req.Draft.Approval != nil {
		auditReason = req.Draft.Approval.AuditReason
	}

	decision := heal.EvaluateApproval(approverRole, risk, auditReason)
	if !decision.Approved {
		return HealPRResult{}, &heal.ApprovalError{
			Code:       decision.ErrorCode,
			HTTPStatus: decision.HTTPStatus,
			Message:    decision.Reason,
		}
	}

	if req.Draft.DryRun == nil || !req.Draft.DryRun.Passed || req.Draft.DryRun.ExitCode != 0 || req.Draft.DryRun.LLMCalls != 0 {
		return HealPRResult{}, &heal.DryRunError{
			Code:    heal.ErrCodeDryRunFailed,
			Message: "passing $0-LLM dry-run replay (passed=true, exitCode=0, llmCalls=0) is required before opening a Heal PR",
		}
	}

	if len(bytes.TrimSpace(req.PatchedSpecJSON)) == 0 || !json.Valid(req.PatchedSpecJSON) {
		return HealPRResult{}, fmt.Errorf("patched spec JSON must be non-empty valid JSON")
	}

	repoFilePath := filepath.ToSlash(strings.TrimLeft(filepath.Clean(strings.TrimSpace(req.RepoFilePath)), "/"))
	if repoFilePath == "" || repoFilePath == "." || strings.HasPrefix(repoFilePath, "../") {
		return HealPRResult{}, &ConfigError{
			Code:    ErrCodeConfig,
			Message: fmt.Sprintf("invalid repository spec path %q", req.RepoFilePath),
		}
	}

	baseBranch := firstNonEmptyString(req.BaseBranch, c.cfg.BaseBranch, DefaultGitHubBaseBranch)
	branchName := strings.TrimSpace(req.BranchName)
	if branchName == "" {
		testSlug := slugBranchPart(firstNonEmptyString(req.Draft.TestID, "test"))
		runSlug := slugBranchPart(firstNonEmptyString(req.Draft.RunID, fmt.Sprintf("%d", time.Now().Unix())))
		branchName = fmt.Sprintf("assay/heal-%s-%s", testSlug, runSlug)
	}

	title := fmt.Sprintf("fix(assay): heal %s (%s)", firstNonEmptyString(req.Draft.TestID, repoFilePath), risk.EffectivePatchType)
	body := BuildHealPRBody(req, risk, decision)
	repo := strings.TrimSpace(c.cfg.Repo)

	if req.DryRun {
		return HealPRResult{
			Created:    false,
			DryRun:     true,
			Repo:       repo,
			BaseBranch: baseBranch,
			BranchName: branchName,
			Title:      title,
			Body:       body,
		}, nil
	}

	owner, repoName, ok := splitOwnerRepo(repo)
	if !ok {
		return HealPRResult{}, &ConfigError{
			Code:    ErrCodeConfig,
			Message: "GitHub repository (owner/repo) is required via --repo, GITHUB_REPOSITORY, or integrations.github.repo",
		}
	}
	if strings.TrimSpace(c.cfg.Token) == "" {
		return HealPRResult{}, &ConfigError{
			Code:    ErrCodeConfig,
			Message: "GitHub token is required (GITHUB_TOKEN / GH_TOKEN / ASSAY_GITHUB_TOKEN) to open a Heal PR",
		}
	}

	baseSHA, err := c.getBranchSHA(ctx, owner, repoName, baseBranch)
	if err != nil {
		return HealPRResult{}, err
	}
	if err := c.createBranch(ctx, owner, repoName, branchName, baseSHA); err != nil {
		return HealPRResult{}, err
	}

	existingSHA, err := c.getContentSHA(ctx, owner, repoName, repoFilePath, branchName)
	if err != nil {
		return HealPRResult{}, err
	}

	commitMsg := fmt.Sprintf("fix(assay): heal %s via ROLE-06 (%s)", firstNonEmptyString(req.Draft.TestID, repoFilePath), risk.EffectivePatchType)
	commitSHA, err := c.putRepoFile(ctx, owner, repoName, repoFilePath, branchName, commitMsg, existingSHA, req.PatchedSpecJSON)
	if err != nil {
		return HealPRResult{}, err
	}

	prNumber, prURL, err := c.openPullRequest(ctx, owner, repoName, title, branchName, baseBranch, body)
	if err != nil {
		return HealPRResult{}, err
	}

	return HealPRResult{
		Created:    true,
		DryRun:     false,
		Repo:       repo,
		BaseBranch: baseBranch,
		BranchName: branchName,
		CommitSHA:  commitSHA,
		PRNumber:   prNumber,
		PRURL:      prURL,
		Title:      title,
		Body:       body,
	}, nil
}

// BuildHealPRBody formats an auditable Markdown PR description including ADR-007 sign-off,
// $0-LLM Dry-Run proof, RFC 6902 patch ops, unified diff, and scrubbed evidence crops.
func BuildHealPRBody(req HealPRRequest, risk heal.RiskAssessment, decision heal.ApprovalDecision) string {
	var b strings.Builder
	b.WriteString("## Assay Self-Heal Patch Verification\n\n")
	b.WriteString("| Field | Value |\n| --- | --- |\n")
	b.WriteString(fmt.Sprintf("| Test ID | `%s` |\n", firstNonEmptyString(req.Draft.TestID, "unknown")))
	b.WriteString(fmt.Sprintf("| Run ID | `%s` |\n", firstNonEmptyString(req.Draft.RunID, "unknown")))
	b.WriteString(fmt.Sprintf("| Spec Path | `%s` |\n", firstNonEmptyString(req.RepoFilePath, req.Draft.SpecFile)))
	b.WriteString(fmt.Sprintf("| Effective Patch Type | `%s` |\n", risk.EffectivePatchType))
	b.WriteString(fmt.Sprintf("| Required Gate (ADR-007) | `%s` |\n", risk.RequiredRole))
	b.WriteString(fmt.Sprintf("| Approved By Role | `%s` |\n", decision.ApprovedByRole))
	if strings.TrimSpace(decision.AuditReason) != "" {
		b.WriteString(fmt.Sprintf("| Audit Reason | %s |\n", strings.ReplaceAll(decision.AuditReason, "\n", " ")))
	}
	if req.Draft.Proposal != nil {
		b.WriteString(fmt.Sprintf("| Cited Ref | `%s` |\n", firstNonEmptyString(req.Draft.Proposal.CitedRef, "n/a")))
		b.WriteString(fmt.Sprintf("| Rationale | %s |\n", strings.ReplaceAll(req.Draft.Proposal.Rationale, "\n", " ")))
	}

	b.WriteString("\n### $0-LLM Dry-Run Replay Proof\n\n")
	if req.Draft.DryRun != nil {
		b.WriteString(fmt.Sprintf("- **Status**: Passed (`passed=%t`, `exitCode=%d`, `llmCalls=%d`, `stepsPassed=%d/%d`)\n",
			req.Draft.DryRun.Passed,
			req.Draft.DryRun.ExitCode,
			req.Draft.DryRun.LLMCalls,
			req.Draft.DryRun.RunResult.StepsPassed,
			req.Draft.DryRun.RunResult.StepsTotal,
		))
	}

	if req.Draft.Proposal != nil && len(req.Draft.Proposal.JSONPatchOps) > 0 {
		patchJSON, _ := json.MarshalIndent(req.Draft.Proposal.JSONPatchOps, "", "  ")
		b.WriteString("\n### RFC 6902 JSON Patch\n\n```json\n")
		b.Write(patchJSON)
		b.WriteString("\n```\n")
	}

	if diff := strings.TrimSpace(req.Draft.UnifiedDiff); diff != "" {
		b.WriteString("\n### Unified Diff\n\n```diff\n")
		b.WriteString(diff)
		b.WriteString("\n```\n")
	}

	b.WriteString("\n### Scrubbed Evidence & Failure Crops\n\n")
	if len(req.EvidenceArtifactPaths) > 0 {
		for _, p := range req.EvidenceArtifactPaths {
			b.WriteString(fmt.Sprintf("- `%s`\n", p))
		}
	} else if stepID := strings.TrimSpace(req.Draft.FailingStepID); stepID != "" {
		b.WriteString(fmt.Sprintf("- `steps/%s/screenshot-fail.png` (scrubbed Evidence Bundle capture)\n", stepID))
	} else {
		b.WriteString("- Verified against scrubbed Evidence Bundle\n")
	}
	return b.String()
}

func (c *GitHubPRClient) getBranchSHA(ctx context.Context, owner, repo, branch string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/ref/heads/%s",
		c.cfg.APIBaseURL, url.PathEscape(owner), url.PathEscape(repo), escapeGitHubPath(branch))
	var parsed struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &parsed); err != nil {
		return "", err
	}
	if strings.TrimSpace(parsed.Object.SHA) == "" {
		return "", fmt.Errorf("github base branch %q returned empty SHA", branch)
	}
	return parsed.Object.SHA, nil
}

func (c *GitHubPRClient) createBranch(ctx context.Context, owner, repo, branch, sha string) error {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/refs",
		c.cfg.APIBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	payload := map[string]string{
		"ref": "refs/heads/" + branch,
		"sha": sha,
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, payload, nil)
}

func (c *GitHubPRClient) getContentSHA(ctx context.Context, owner, repo, repoFilePath, ref string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s",
		c.cfg.APIBaseURL, url.PathEscape(owner), url.PathEscape(repo), escapeGitHubPath(repoFilePath), url.QueryEscape(ref))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	c.setHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github GET contents failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("github GET contents returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	return parsed.SHA, nil
}

func (c *GitHubPRClient) putRepoFile(ctx context.Context, owner, repo, repoFilePath, branch, message, existingSHA string, content []byte) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s",
		c.cfg.APIBaseURL, url.PathEscape(owner), url.PathEscape(repo), escapeGitHubPath(repoFilePath))
	payload := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  branch,
	}
	if strings.TrimSpace(existingSHA) != "" {
		payload["sha"] = existingSHA
	}
	var parsed struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := c.doJSON(ctx, http.MethodPut, endpoint, payload, &parsed); err != nil {
		return "", err
	}
	return parsed.Commit.SHA, nil
}

func (c *GitHubPRClient) openPullRequest(ctx context.Context, owner, repo, title, head, base, body string) (int, string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls",
		c.cfg.APIBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	payload := map[string]string{
		"title": title,
		"head":  head,
		"base":  base,
		"body":  body,
	}
	var parsed struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &parsed); err != nil {
		return 0, "", err
	}
	return parsed.Number, parsed.HTMLURL, nil
}

func (c *GitHubPRClient) setHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if req.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
}

func (c *GitHubPRClient) doJSON(ctx context.Context, method, endpoint string, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return err
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github %s %s failed: %w", method, endpoint, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("github %s %s returned HTTP %d: %s", method, endpoint, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("parse github response from %s: %w", endpoint, err)
		}
	}
	return nil
}

func splitOwnerRepo(repo string) (string, string, bool) {
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", false
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}

func escapeGitHubPath(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func slugBranchPart(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	res := strings.Trim(b.String(), "-")
	if len(res) > 36 {
		res = strings.TrimRight(res[:36], "-")
	}
	if res == "" {
		return "patch"
	}
	return res
}

