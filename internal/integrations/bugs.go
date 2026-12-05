// Package integrations implements Jira/Linear bug filing, outbound AC coverage sync, and Slack Block Kit alerts (PRD-017, PRD-020, SRS-021, SRS-024).
package integrations

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/triage"
)

const (
	// ProviderJira targets Jira Cloud/Server REST API v3.
	ProviderJira = "jira"
	// ProviderLinear targets Linear GraphQL API.
	ProviderLinear = "linear"
	// DefaultLinearGraphQLURL is the canonical Linear GraphQL endpoint.
	DefaultLinearGraphQLURL = "https://api.linear.app/graphql"

	// ErrCodeConfig indicates missing or invalid tracker configuration / credentials.
	ErrCodeConfig = "ASY-INT-CONFIG"
	// ErrCodeUnredacted indicates an unredacted Evidence Bundle was rejected prior to external export.
	ErrCodeUnredacted = "ASY-EVID-REDACT"
)

// ConfigError reports missing integration credentials, unsupported providers, or redaction preconditions.
type ConfigError struct {
	Code    string
	Message string
}

func (e *ConfigError) Error() string {
	code := e.Code
	if code == "" {
		code = ErrCodeConfig
	}
	return fmt.Sprintf("%s: %s", code, e.Message)
}

// TrackerConfig holds Jira REST v3 and Linear GraphQL connection settings loaded from env or Studio config.
type TrackerConfig struct {
	JiraURL       string `json:"jiraUrl,omitempty"`
	JiraEmail     string `json:"jiraEmail,omitempty"`
	JiraToken     string `json:"jiraToken,omitempty"`
	JiraProject   string `json:"jiraProject,omitempty"`
	JiraIssueType string `json:"jiraIssueType,omitempty"`

	LinearURL    string `json:"linearUrl,omitempty"`
	LinearAPIKey string `json:"linearApiKey,omitempty"`
	LinearTeamID string `json:"linearTeamId,omitempty"`
}

// LoadTrackerConfigFromEnv reads Jira and Linear integration credentials from ASSAY_* environment variables.
func LoadTrackerConfigFromEnv() TrackerConfig {
	issueType := strings.TrimSpace(os.Getenv("ASSAY_JIRA_ISSUE_TYPE"))
	if issueType == "" {
		issueType = "Bug"
	}
	linearURL := strings.TrimSpace(os.Getenv("ASSAY_LINEAR_URL"))
	if linearURL == "" {
		linearURL = DefaultLinearGraphQLURL
	}
	linearTeam := strings.TrimSpace(os.Getenv("ASSAY_LINEAR_TEAM_ID"))
	if linearTeam == "" {
		linearTeam = strings.TrimSpace(os.Getenv("ASSAY_LINEAR_TEAM"))
	}
	return TrackerConfig{
		JiraURL:       strings.TrimRight(strings.TrimSpace(os.Getenv("ASSAY_JIRA_URL")), "/"),
		JiraEmail:     strings.TrimSpace(os.Getenv("ASSAY_JIRA_EMAIL")),
		JiraToken:     strings.TrimSpace(os.Getenv("ASSAY_JIRA_TOKEN")),
		JiraProject:   strings.TrimSpace(os.Getenv("ASSAY_JIRA_PROJECT")),
		JiraIssueType: issueType,
		LinearURL:     linearURL,
		LinearAPIKey:  strings.TrimSpace(os.Getenv("ASSAY_LINEAR_API_KEY")),
		LinearTeamID:  linearTeam,
	}
}

// BugFilingRequest supplies triage and Evidence Bundle context for 1-click bug creation.
type BugFilingRequest struct {
	Provider      string                `json:"provider,omitempty"`
	RunID         string                `json:"runId"`
	TestID        string                `json:"testId"`
	SpecFile      string                `json:"specFile,omitempty"`
	BaseURL       string                `json:"baseUrl,omitempty"`
	FailingStepID string                `json:"failingStepId,omitempty"`
	ErrorCode     string                `json:"errorCode,omitempty"`
	ErrorMessage  string                `json:"errorMessage,omitempty"`
	Triage        *triage.Report        `json:"triage,omitempty"`
	Bundle        *triage.BundleContext `json:"bundle,omitempty"`
	BundleDir     string                `json:"bundleDir,omitempty"`
	Labels        []string              `json:"labels,omitempty"`
	DryRun        bool                  `json:"dryRun,omitempty"`
}

// BugDraft holds the scrubbed human-readable bug body and tracker-specific API payload.
type BugDraft struct {
	Title           string         `json:"title"`
	MarkdownBody    string         `json:"markdownBody"`
	ReproCommand    string         `json:"reproCommand"`
	ProviderPayload map[string]any `json:"providerPayload"`
}

// BugFilingResult reports created ticket metadata or dry-run preview payloads.
type BugFilingResult struct {
	Provider string   `json:"provider"`
	DryRun   bool     `json:"dryRun"`
	Created  bool     `json:"created"`
	IssueID  string   `json:"issueId,omitempty"`
	IssueKey string   `json:"issueKey,omitempty"`
	IssueURL string   `json:"issueUrl,omitempty"`
	Draft    BugDraft `json:"draft"`
}

// ResolveProvider selects an explicit provider or auto-detects Jira/Linear from cfg.
func ResolveProvider(requested string, cfg TrackerConfig, allowDefaultForDryRun bool) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(requested))
	if norm != "" {
		switch norm {
		case ProviderJira, ProviderLinear:
			return norm, nil
		default:
			return "", &ConfigError{
				Code:    ErrCodeConfig,
				Message: fmt.Sprintf("unsupported tracker provider %q (supported: jira, linear)", requested),
			}
		}
	}
	if cfg.JiraURL != "" && cfg.JiraToken != "" {
		return ProviderJira, nil
	}
	if cfg.LinearAPIKey != "" {
		return ProviderLinear, nil
	}
	if allowDefaultForDryRun {
		return ProviderJira, nil
	}
	return "", &ConfigError{
		Code:    ErrCodeConfig,
		Message: "no issue tracker configured (set ASSAY_JIRA_URL + ASSAY_JIRA_TOKEN + ASSAY_JIRA_PROJECT, or ASSAY_LINEAR_API_KEY + ASSAY_LINEAR_TEAM_ID)",
	}
}

// BuildBugDraft prepares a scrubbed Markdown report and provider-specific payload (Jira ADF or Linear GraphQL).
func BuildBugDraft(req BugFilingRequest, provider string, cfg TrackerConfig) (BugDraft, error) {
	scrubber := evidence.NewScrubber()
	scrub := func(s string) string {
		out, _ := scrubber.ScrubText(strings.TrimSpace(s))
		return out
	}

	bctx := req.Bundle
	if strings.TrimSpace(req.BundleDir) != "" {
		manifestPath := filepath.Join(req.BundleDir, "evidence.manifest.json")
		if _, err := os.Stat(manifestPath); err == nil {
			man, mErr := evidence.LoadManifest(manifestPath)
			if mErr != nil {
				return BugDraft{}, &ConfigError{
					Code:    ErrCodeUnredacted,
					Message: fmt.Sprintf("invalid evidence manifest before external export: %v", mErr),
				}
			}
			if !man.RedactionSummary.RedactionVerified {
				return BugDraft{}, &ConfigError{
					Code:    ErrCodeUnredacted,
					Message: fmt.Sprintf("refusing to export unredacted bundle %s (redactionVerified=false)", req.BundleDir),
				}
			}
		}
		if bctx == nil {
			loaded, _, loadErr := triage.LoadBundleContext(req.BundleDir)
			if loadErr == nil {
				bctx = &loaded
			}
		}
	}

	testID := scrub(firstNonEmptyString(req.TestID, bundleTestID(bctx), "unknown-test"))
	runID := scrub(firstNonEmptyString(req.RunID, bundleRunID(bctx), "unknown-run"))
	errCode := scrub(firstNonEmptyString(req.ErrorCode, bundleErrorCode(bctx)))
	errMsg := scrub(firstNonEmptyString(req.ErrorMessage, bundleErrorMsg(bctx)))

	summary := ""
	category := ""
	confidence := 0.0
	var citations []string
	nextAction := ""
	if req.Triage != nil {
		summary = scrub(req.Triage.Summary)
		category = scrub(string(req.Triage.Category))
		confidence = req.Triage.Confidence
		for _, c := range req.Triage.CitedEvidenceIDs {
			citations = append(citations, scrub(c))
		}
		nextAction = scrub(req.Triage.RecommendedNextAction)
	}

	headline := summary
	if headline == "" {
		headline = errMsg
	}
	if headline == "" {
		headline = "QA failure detected by Assay"
	}
	if len(headline) > 100 {
		headline = strings.TrimSpace(headline[:97]) + "..."
	}
	title := fmt.Sprintf("[Assay %s] %s: %s", firstNonEmptyString(category, "BUG"), testID, headline)

	repro := formatBugReproCommand(req.SpecFile, testID, scrub(req.BaseURL), scrub(req.FailingStepID))

	var md strings.Builder
	md.WriteString("## Assay Automated Bug Report\n\n")
	fmt.Fprintf(&md, "- **Test ID:** `%s`\n", testID)
	fmt.Fprintf(&md, "- **Run ID:** `%s`\n", runID)
	if req.FailingStepID != "" {
		fmt.Fprintf(&md, "- **Failing Step:** `%s`\n", scrub(req.FailingStepID))
	}
	if errCode != "" {
		fmt.Fprintf(&md, "- **Error Code:** `%s`\n", errCode)
	}
	if category != "" {
		fmt.Fprintf(&md, "- **Triage Category:** `%s` (confidence %.0f%%)\n", category, confidence*100)
	}
	if summary != "" {
		md.WriteString("\n### ROLE-05 Triage Summary\n")
		md.WriteString(summary + "\n")
		if len(citations) > 0 {
			fmt.Fprintf(&md, "- **Cited Evidence IDs:** `%s`\n", strings.Join(citations, "`, `"))
		}
		if nextAction != "" {
			fmt.Fprintf(&md, "- **Recommended Next Action:** %s\n", nextAction)
		}
	}
	if errMsg != "" {
		md.WriteString("\n### Failure Detail\n")
		md.WriteString("```\n" + errMsg + "\n```\n")
	}

	if bctx != nil {
		if len(bctx.FailedOrKeyRequests) > 0 {
			md.WriteString("\n### Redacted HAR Excerpt\n")
			for i, rq := range bctx.FailedOrKeyRequests {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&md, "- `%s`: `%s %s` -> HTTP `%d`\n", scrub(rq.ID), scrub(rq.Method), scrub(rq.URL), rq.Status)
			}
		}
		if len(bctx.ConsoleErrors) > 0 || len(bctx.PageErrors) > 0 {
			md.WriteString("\n### Scrubbed Console & Page Errors\n")
			for i, ce := range bctx.ConsoleErrors {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&md, "- `%s`: %s\n", scrub(ce.ID), scrub(ce.Text))
			}
			for i, pe := range bctx.PageErrors {
				if i >= 5 {
					break
				}
				fmt.Fprintf(&md, "- `%s`: %s\n", scrub(pe.ID), scrub(pe.Message))
			}
		}
		if len(bctx.SnapshotDiffs) > 0 {
			md.WriteString("\n### DOM / AX Snapshot Diff\n")
			diff := bctx.SnapshotDiffs[0]
			fmt.Fprintf(&md, "- `%s` (`%s`):\n```diff\n%s\n```\n", scrub(diff.ID), scrub(diff.StepID), scrub(truncateRunes(diff.Diff, 1200)))
		}
	}

	md.WriteString("\n### Local Repro\n")
	fmt.Fprintf(&md, "```bash\n%s\n```\n", repro)

	labels := dedupeCleanLabels(append([]string{"assay", "qa-bug"}, req.Labels...))
	bodyMD := md.String()

	var payload map[string]any
	switch provider {
	case ProviderLinear:
		payload = buildLinearCreateIssuePayload(cfg.LinearTeamID, title, bodyMD)
	default:
		issueType := cfg.JiraIssueType
		if strings.TrimSpace(issueType) == "" {
			issueType = "Bug"
		}
		payload = map[string]any{
			"fields": map[string]any{
				"project":     map[string]any{"key": cfg.JiraProject},
				"summary":     title,
				"issuetype":   map[string]any{"name": issueType},
				"labels":      labels,
				"description": buildJiraADFDoc(bodyMD),
			},
		}
	}

	return BugDraft{
		Title:           title,
		MarkdownBody:    bodyMD,
		ReproCommand:    repro,
		ProviderPayload: payload,
	}, nil
}

// FileBug builds a scrubbed bug draft and either returns a preview (DryRun) or creates a Jira/Linear ticket.
func FileBug(ctx context.Context, req BugFilingRequest, cfg TrackerConfig, client *http.Client) (BugFilingResult, error) {
	provider, err := ResolveProvider(req.Provider, cfg, req.DryRun)
	if err != nil {
		return BugFilingResult{}, err
	}

	draft, err := BuildBugDraft(req, provider, cfg)
	if err != nil {
		return BugFilingResult{}, err
	}

	if req.DryRun {
		return BugFilingResult{
			Provider: provider,
			DryRun:   true,
			Created:  false,
			Draft:    draft,
		}, nil
	}

	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	switch provider {
	case ProviderJira:
		if cfg.JiraURL == "" || cfg.JiraToken == "" || cfg.JiraProject == "" {
			return BugFilingResult{}, &ConfigError{
				Code:    ErrCodeConfig,
				Message: "jira bug filing requires ASSAY_JIRA_URL, ASSAY_JIRA_TOKEN, and ASSAY_JIRA_PROJECT",
			}
		}
		endpoint := strings.TrimRight(cfg.JiraURL, "/") + "/rest/api/3/issue"
		headers := jiraAuthHeaders(cfg)
		respMap, status, err := doJSONRequest(ctx, client, http.MethodPost, endpoint, headers, draft.ProviderPayload)
		if err != nil {
			return BugFilingResult{}, fmt.Errorf("jira create issue (HTTP %d): %w", status, err)
		}
		id, _ := respMap["id"].(string)
		key, _ := respMap["key"].(string)
		browseURL := ""
		if key != "" {
			browseURL = strings.TrimRight(cfg.JiraURL, "/") + "/browse/" + key
		}
		return BugFilingResult{
			Provider: ProviderJira,
			Created:  true,
			IssueID:  id,
			IssueKey: key,
			IssueURL: browseURL,
			Draft:    draft,
		}, nil

	case ProviderLinear:
		if cfg.LinearAPIKey == "" || cfg.LinearTeamID == "" {
			return BugFilingResult{}, &ConfigError{
				Code:    ErrCodeConfig,
				Message: "linear bug filing requires ASSAY_LINEAR_API_KEY and ASSAY_LINEAR_TEAM_ID",
			}
		}
		endpoint := cfg.LinearURL
		if strings.TrimSpace(endpoint) == "" {
			endpoint = DefaultLinearGraphQLURL
		}
		headers := map[string]string{
			"Authorization": cfg.LinearAPIKey,
			"Content-Type":  "application/json",
		}
		respMap, status, err := doJSONRequest(ctx, client, http.MethodPost, endpoint, headers, draft.ProviderPayload)
		if err != nil {
			return BugFilingResult{}, fmt.Errorf("linear create issue (HTTP %d): %w", status, err)
		}
		if errMsg := extractGraphQLError(respMap); errMsg != "" {
			return BugFilingResult{}, fmt.Errorf("linear GraphQL error: %s", errMsg)
		}
		issueID, identifier, issueURL := parseLinearIssueCreateResponse(respMap)
		return BugFilingResult{
			Provider: ProviderLinear,
			Created:  true,
			IssueID:  issueID,
			IssueKey: identifier,
			IssueURL: issueURL,
			Draft:    draft,
		}, nil

	default:
		return BugFilingResult{}, &ConfigError{
			Code:    ErrCodeConfig,
			Message: fmt.Sprintf("unsupported provider %q", provider),
		}
	}
}

func buildLinearCreateIssuePayload(teamID, title, description string) map[string]any {
	mutation := `mutation AssayIssueCreate($input: IssueCreateInput!) {
  issueCreate(input: $input) {
    success
    issue {
      id
      identifier
      url
    }
  }
}`
	return map[string]any{
		"query": mutation,
		"variables": map[string]any{
			"input": map[string]any{
				"teamId":      teamID,
				"title":       title,
				"description": description,
			},
		},
	}
}

func parseLinearIssueCreateResponse(resp map[string]any) (id, identifier, issueURL string) {
	data, _ := resp["data"].(map[string]any)
	ic, _ := data["issueCreate"].(map[string]any)
	issue, _ := ic["issue"].(map[string]any)
	id, _ = issue["id"].(string)
	identifier, _ = issue["identifier"].(string)
	issueURL, _ = issue["url"].(string)
	return id, identifier, issueURL
}

func buildJiraADFDoc(markdownText string) map[string]any {
	paragraphs := strings.Split(strings.TrimSpace(markdownText), "\n\n")
	content := make([]map[string]any, 0, len(paragraphs))
	for _, p := range paragraphs {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		content = append(content, map[string]any{
			"type": "paragraph",
			"content": []map[string]any{{
				"type": "text",
				"text": trimmed,
			}},
		})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{
			"type":    "paragraph",
			"content": []map[string]any{{"type": "text", "text": "Assay bug report"}},
		})
	}
	return map[string]any{
		"type":    "doc",
		"version": 1,
		"content": content,
	}
}

func jiraAuthHeaders(cfg TrackerConfig) map[string]string {
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}
	if strings.TrimSpace(cfg.JiraEmail) != "" {
		creds := base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(cfg.JiraEmail) + ":" + cfg.JiraToken))
		headers["Authorization"] = "Basic " + creds
	} else {
		headers["Authorization"] = "Bearer " + cfg.JiraToken
	}
	return headers
}

func doJSONRequest(
	ctx context.Context,
	client *http.Client,
	method string,
	endpoint string,
	headers map[string]string,
	body any,
) (map[string]any, int, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal request JSON: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(respBytes))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return nil, resp.StatusCode, fmt.Errorf("%s", msg)
	}
	if len(bytes.TrimSpace(respBytes)) == 0 {
		return map[string]any{}, resp.StatusCode, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("decode response JSON: %w", err)
	}
	return parsed, resp.StatusCode, nil
}

func extractGraphQLError(resp map[string]any) string {
	errs, _ := resp["errors"].([]any)
	if len(errs) == 0 {
		return ""
	}
	first, _ := errs[0].(map[string]any)
	msg, _ := first["message"].(string)
	if msg == "" {
		return "unknown GraphQL error"
	}
	return msg
}

func formatBugReproCommand(specFile, testID, baseURL, stepID string) string {
	target := strings.TrimSpace(specFile)
	if target == "" {
		target = testID + ".assay.json"
	}
	cmd := "assay run " + target
	if baseURL != "" {
		cmd += " --base-url " + baseURL
	}
	if stepID != "" {
		cmd += " --step " + stepID
	}
	return cmd
}

func dedupeCleanLabels(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func bundleTestID(b *triage.BundleContext) string {
	if b == nil {
		return ""
	}
	return b.TestID
}

func bundleRunID(b *triage.BundleContext) string {
	if b == nil {
		return ""
	}
	return b.RunID
}

func bundleErrorCode(b *triage.BundleContext) string {
	if b == nil {
		return ""
	}
	return b.ErrorCode
}

func bundleErrorMsg(b *triage.BundleContext) string {
	if b == nil {
		return ""
	}
	return b.ErrorMessage
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i] + "\n...[truncated]"
		}
		n++
	}
	return s
}
