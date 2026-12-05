package integrations

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/evidence"
)

const (
	// JiraCoverageMarker identifies idempotent Assay AC coverage comments in Jira issues.
	JiraCoverageMarker = "[assay-coverage-sync]"
	// LinearCoverageMarker identifies idempotent Assay AC coverage comments in Linear issues.
	LinearCoverageMarker = "<!-- assay-coverage-sync -->"
)

// CoveragePushItem captures the per-story comment create/update outcome during `assay coverage --push`.
type CoveragePushItem struct {
	StoryID   string `json:"storyId"`
	Provider  string `json:"provider"`
	Action    string `json:"action"` // "created" | "updated" | "skipped" | "failed"
	CommentID string `json:"commentId,omitempty"`
	Error     string `json:"error,omitempty"`
}

// CoveragePushReport summarizes outbound AC coverage synchronization back to Jira/Linear.
type CoveragePushReport struct {
	Provider string             `json:"provider"`
	Pushed   int                `json:"pushed"`
	Updated  int                `json:"updated"`
	Failed   int                `json:"failed"`
	Items    []CoveragePushItem `json:"items,omitempty"`
	Warnings []string           `json:"warnings,omitempty"`
}

// PushCoverageToTracker pushes grouped AC coverage summaries idempotently to Jira/Linear tickets.
// Tracker outages and missing credentials degrade non-fatally into Warnings so CI never breaks.
func PushCoverageToTracker(
	ctx context.Context,
	matrix coverage.Matrix,
	provider string,
	cfg TrackerConfig,
	client *http.Client,
) CoveragePushReport {
	resolvedProv, err := ResolveProvider(provider, cfg, false)
	if err != nil {
		return CoveragePushReport{
			Warnings: []string{fmt.Sprintf("coverage push skipped (%v)", err)},
		}
	}

	if resolvedProv == ProviderJira && (cfg.JiraURL == "" || cfg.JiraToken == "") {
		return CoveragePushReport{
			Provider: ProviderJira,
			Warnings: []string{"coverage push skipped: ASSAY_JIRA_URL and ASSAY_JIRA_TOKEN are required"},
		}
	}
	if resolvedProv == ProviderLinear && cfg.LinearAPIKey == "" {
		return CoveragePushReport{
			Provider: ProviderLinear,
			Warnings: []string{"coverage push skipped: ASSAY_LINEAR_API_KEY is required"},
		}
	}

	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	byStory := make(map[string][]coverage.Entry)
	for _, entry := range matrix.Entries {
		story := strings.TrimSpace(entry.StoryID)
		if story == "" || strings.EqualFold(story, "UNLINKED") {
			continue
		}
		byStory[story] = append(byStory[story], entry)
	}

	stories := make([]string, 0, len(byStory))
	for story := range byStory {
		stories = append(stories, story)
	}
	sort.Strings(stories)

	rep := CoveragePushReport{
		Provider: resolvedProv,
		Items:    make([]CoveragePushItem, 0, len(stories)),
	}
	if len(stories) == 0 {
		rep.Warnings = append(rep.Warnings, "coverage push: no linked storyIds present in AC coverage entries")
		return rep
	}

	for _, story := range stories {
		entries := byStory[story]
		var item CoveragePushItem
		switch resolvedProv {
		case ProviderJira:
			bodyText := formatCoverageCommentText(JiraCoverageMarker, story, entries, matrix)
			item = upsertJiraCoverageComment(ctx, story, bodyText, cfg, client)
		case ProviderLinear:
			bodyText := formatCoverageCommentText(LinearCoverageMarker, story, entries, matrix)
			item = upsertLinearCoverageComment(ctx, story, bodyText, cfg, client)
		}
		switch item.Action {
		case "created":
			rep.Pushed++
		case "updated":
			rep.Updated++
		case "failed":
			rep.Failed++
			if item.Error != "" {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("coverage push %s (%s): %s", story, resolvedProv, item.Error))
			}
		}
		rep.Items = append(rep.Items, item)
	}
	return rep
}

func formatCoverageCommentText(marker, storyID string, entries []coverage.Entry, matrix coverage.Matrix) string {
	scrubber := evidence.NewScrubber()
	scrub := func(s string) string {
		out, _ := scrubber.ScrubText(s)
		return out
	}

	passing := 0
	for _, e := range entries {
		if e.Status == coverage.StatusCoveredPassing {
			passing++
		}
	}
	pct := 0.0
	if len(entries) > 0 {
		pct = float64(passing) * 100.0 / float64(len(entries))
	}

	var b strings.Builder
	b.WriteString(marker + "\n")
	fmt.Fprintf(&b, "Assay AC Coverage Sync for %s: %.1f%% (%d/%d COVERED_PASSING, overall=%.1f%%)\n",
		scrub(storyID), pct, passing, len(entries), matrix.Summary.CoveragePct)
	for _, e := range entries {
		testNames := make([]string, 0, len(e.LinkedTests))
		for _, lt := range e.LinkedTests {
			testNames = append(testNames, lt.TestID)
		}
		linked := "none"
		if len(testNames) > 0 {
			linked = strings.Join(testNames, ", ")
		}
		fmt.Fprintf(&b, "- %s | %s | run=%s | flake=%.1f%% | tests=%s\n",
			scrub(e.ACID), e.Status, scrub(e.LastRunStatus), e.MaxFlakeScore, scrub(linked))
	}
	return strings.TrimRight(b.String(), "\n")
}

func upsertJiraCoverageComment(
	ctx context.Context,
	storyKey string,
	commentText string,
	cfg TrackerConfig,
	client *http.Client,
) CoveragePushItem {
	item := CoveragePushItem{StoryID: storyKey, Provider: ProviderJira}
	base := strings.TrimRight(cfg.JiraURL, "/")
	commentsURL := fmt.Sprintf("%s/rest/api/3/issue/%s/comment", base, url.PathEscape(storyKey))
	headers := jiraAuthHeaders(cfg)

	existingMap, status, listErr := doJSONRequest(ctx, client, http.MethodGet, commentsURL, headers, nil)
	if listErr != nil {
		item.Action = "failed"
		item.Error = fmt.Sprintf("list comments (HTTP %d): %v", status, listErr)
		return item
	}

	existingID := findJiraCoverageCommentID(existingMap)
	payload := map[string]any{
		"body": buildJiraADFDoc(commentText),
	}

	if existingID != "" {
		updateURL := fmt.Sprintf("%s/rest/api/3/issue/%s/comment/%s", base, url.PathEscape(storyKey), url.PathEscape(existingID))
		respMap, uStatus, uErr := doJSONRequest(ctx, client, http.MethodPut, updateURL, headers, payload)
		if uErr != nil {
			item.Action = "failed"
			item.Error = fmt.Sprintf("update comment (HTTP %d): %v", uStatus, uErr)
			return item
		}
		if id, ok := respMap["id"].(string); ok && id != "" {
			item.CommentID = id
		} else {
			item.CommentID = existingID
		}
		item.Action = "updated"
		return item
	}

	respMap, cStatus, cErr := doJSONRequest(ctx, client, http.MethodPost, commentsURL, headers, payload)
	if cErr != nil {
		item.Action = "failed"
		item.Error = fmt.Sprintf("create comment (HTTP %d): %v", cStatus, cErr)
		return item
	}
	if id, ok := respMap["id"].(string); ok {
		item.CommentID = id
	}
	item.Action = "created"
	return item
}

func findJiraCoverageCommentID(resp map[string]any) string {
	rawComments, _ := resp["comments"].([]any)
	for _, rc := range rawComments {
		cm, ok := rc.(map[string]any)
		if !ok {
			continue
		}
		id, _ := cm["id"].(string)
		rawBody, _ := json.Marshal(cm["body"])
		if strings.Contains(string(rawBody), JiraCoverageMarker) {
			return id
		}
	}
	return ""
}

func upsertLinearCoverageComment(
	ctx context.Context,
	storyID string,
	commentBody string,
	cfg TrackerConfig,
	client *http.Client,
) CoveragePushItem {
	item := CoveragePushItem{StoryID: storyID, Provider: ProviderLinear}
	endpoint := cfg.LinearURL
	if strings.TrimSpace(endpoint) == "" {
		endpoint = DefaultLinearGraphQLURL
	}
	headers := map[string]string{
		"Authorization": cfg.LinearAPIKey,
		"Content-Type":  "application/json",
	}

	lookupQuery := `query AssayCoverageLookup($id: String!) {
  issue(id: $id) {
    id
    identifier
    comments(first: 50) {
      nodes { id body }
    }
  }
}`
	lookupResp, status, err := doJSONRequest(ctx, client, http.MethodPost, endpoint, headers, map[string]any{
		"query":     lookupQuery,
		"variables": map[string]any{"id": storyID},
	})
	if err != nil {
		item.Action = "failed"
		item.Error = fmt.Sprintf("lookup issue (HTTP %d): %v", status, err)
		return item
	}
	if gErr := extractGraphQLError(lookupResp); gErr != "" {
		item.Action = "failed"
		item.Error = gErr
		return item
	}

	issueUUID, existingCommentID := parseLinearIssueComments(lookupResp)
	if issueUUID == "" {
		issueUUID = storyID
	}

	if existingCommentID != "" {
		updateMut := `mutation AssayCoverageUpdate($id: String!, $body: String!) {
  commentUpdate(id: $id, input: { body: $body }) {
    success
    comment { id }
  }
}`
		uResp, uStatus, uErr := doJSONRequest(ctx, client, http.MethodPost, endpoint, headers, map[string]any{
			"query":     updateMut,
			"variables": map[string]any{"id": existingCommentID, "body": commentBody},
		})
		if uErr != nil {
			item.Action = "failed"
			item.Error = fmt.Sprintf("update comment (HTTP %d): %v", uStatus, uErr)
			return item
		}
		if gErr := extractGraphQLError(uResp); gErr != "" {
			item.Action = "failed"
			item.Error = gErr
			return item
		}
		item.Action = "updated"
		item.CommentID = existingCommentID
		return item
	}

	createMut := `mutation AssayCoverageCreate($issueId: String!, $body: String!) {
  commentCreate(input: { issueId: $issueId, body: $body }) {
    success
    comment { id }
  }
}`
	cResp, cStatus, cErr := doJSONRequest(ctx, client, http.MethodPost, endpoint, headers, map[string]any{
		"query":     createMut,
		"variables": map[string]any{"issueId": issueUUID, "body": commentBody},
	})
	if cErr != nil {
		item.Action = "failed"
		item.Error = fmt.Sprintf("create comment (HTTP %d): %v", cStatus, cErr)
		return item
	}
	if gErr := extractGraphQLError(cResp); gErr != "" {
		item.Action = "failed"
		item.Error = gErr
		return item
	}
	item.Action = "created"
	if dataMap, ok := cResp["data"].(map[string]any); ok {
		if cc, ok := dataMap["commentCreate"].(map[string]any); ok {
			if cObj, ok := cc["comment"].(map[string]any); ok {
				item.CommentID, _ = cObj["id"].(string)
			}
		}
	}
	return item
}

func parseLinearIssueComments(resp map[string]any) (issueID, matchingCommentID string) {
	data, _ := resp["data"].(map[string]any)
	issue, _ := data["issue"].(map[string]any)
	issueID, _ = issue["id"].(string)
	comments, _ := issue["comments"].(map[string]any)
	nodes, _ := comments["nodes"].([]any)
	for _, rn := range nodes {
		cm, ok := rn.(map[string]any)
		if !ok {
			continue
		}
		body, _ := cm["body"].(string)
		if strings.Contains(body, LinearCoverageMarker) {
			id, _ := cm["id"].(string)
			return issueID, id
		}
	}
	return issueID, ""
}
