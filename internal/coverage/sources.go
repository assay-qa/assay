package coverage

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
	"regexp"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/generate"
)

var (
	reStoryHeader     = regexp.MustCompile(`(?i)^(?:#+\s*)?(?:story|epic|issue)\s*[:\-]?\s*([A-Z][A-Z0-9]+-\d+)\b(?:\s*[:\-]\s*(.*))?$`)
	reFullACPrefix    = regexp.MustCompile(`(?i)^[-*+]?\s*\[?\s*(([A-Z][A-Z0-9]+-\d+)(?:[#:\-])AC[-_]?(\d+))\s*\]?\s*[:\-–.]\s*(.+)$`)
	reGenericACPrefix = regexp.MustCompile(`(?i)^[-*+]?\s*\[?\s*(AC[-_]?\d+)\s*\]?\s*[:\-–.]\s*(.+)$`)
)

// LoadACFile reads an AC/story document (.json, .md, .txt) from disk and parses structured AcceptanceCriterion entries.
func LoadACFile(path string) ([]AcceptanceCriterion, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ac file %s: %w", path, err)
	}
	return ParseACDocument(string(raw), path), nil
}

// ParseACDocument parses JSON story specs or Markdown/text AC checklists into normalized AcceptanceCriterion items.
func ParseACDocument(raw, source string) []AcceptanceCriterion {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if items := parseACJSONDocument(trimmed, source); len(items) > 0 {
			return dedupeCriteria(items)
		}
	}

	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	currentStory := ""
	currentTitle := ""
	var items []AcceptanceCriterion

	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if m := reStoryHeader.FindStringSubmatch(t); len(m) >= 2 {
			currentStory = strings.ToUpper(strings.TrimSpace(m[1]))
			if len(m) >= 3 {
				currentTitle = strings.TrimSpace(m[2])
			}
			continue
		}
		if m := reFullACPrefix.FindStringSubmatch(t); len(m) == 5 {
			story := strings.ToUpper(strings.TrimSpace(m[2]))
			num := strings.TrimSpace(m[3])
			text := strings.TrimSpace(m[4])
			items = append(items, AcceptanceCriterion{
				ID:      fmt.Sprintf("%s#AC-%s", story, num),
				StoryID: story,
				Title:   currentTitle,
				Text:    text,
				Source:  source,
			})
			continue
		}
		if m := reGenericACPrefix.FindStringSubmatch(t); len(m) == 3 {
			acID := formatACCanonical(currentStory, normalizeACToken(m[1]))
			items = append(items, AcceptanceCriterion{
				ID:      acID,
				StoryID: currentStory,
				Title:   currentTitle,
				Text:    strings.TrimSpace(m[2]),
				Source:  source,
			})
			continue
		}
	}

	if len(items) == 0 {
		parsed := generate.ParseACs(trimmed, currentStory, "")
		for _, p := range parsed {
			story, clause := splitStoryClause(p.ID)
			if story == "" {
				story = currentStory
			}
			items = append(items, AcceptanceCriterion{
				ID:      formatACCanonical(story, normalizeACToken(clause)),
				StoryID: story,
				Title:   currentTitle,
				Text:    p.Text,
				Source:  source,
			})
		}
	}

	return dedupeCriteria(items)
}

func parseACJSONDocument(raw, source string) []AcceptanceCriterion {
	if strings.HasPrefix(raw, "[") {
		var arr []map[string]any
		if json.Unmarshal([]byte(raw), &arr) == nil && len(arr) > 0 {
			var out []AcceptanceCriterion
			for idx, item := range arr {
				out = append(out, criterionFromMap(item, "", "", source, idx)...)
			}
			return out
		}
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc == nil {
		return nil
	}

	if rawStories, ok := doc["stories"].([]any); ok {
		var out []AcceptanceCriterion
		for _, rs := range rawStories {
			sObj, ok := rs.(map[string]any)
			if !ok {
				continue
			}
			storyID := strings.ToUpper(firstNonEmpty(stringVal(sObj["id"]), stringVal(sObj["key"]), stringVal(sObj["storyId"])))
			storyTitle := stringVal(sObj["title"])
			out = append(out, criteriaFromStoryObject(sObj, storyID, storyTitle, source)...)
		}
		return out
	}

	storyID := strings.ToUpper(firstNonEmpty(stringVal(doc["id"]), stringVal(doc["key"]), stringVal(doc["storyId"])))
	storyTitle := firstNonEmpty(stringVal(doc["title"]), stringVal(doc["summary"]))
	return criteriaFromStoryObject(doc, storyID, storyTitle, source)
}

func criteriaFromStoryObject(obj map[string]any, storyID, storyTitle, source string) []AcceptanceCriterion {
	var out []AcceptanceCriterion
	for _, key := range []string{"acs", "acceptanceCriteria", "acceptance_criteria", "criteria"} {
		val, ok := obj[key]
		if !ok {
			continue
		}
		switch typed := val.(type) {
		case string:
			parsed := ParseACDocument(typed, source)
			for i := range parsed {
				if parsed[i].StoryID == "" && storyID != "" {
					parsed[i].StoryID = storyID
					parsed[i].ID = formatACCanonical(storyID, parsed[i].ID)
				}
				if parsed[i].Title == "" {
					parsed[i].Title = storyTitle
				}
			}
			out = append(out, parsed...)
		case []any:
			for idx, rawItem := range typed {
				switch item := rawItem.(type) {
				case string:
					text := strings.TrimSpace(item)
					if text == "" {
						continue
					}
					id := fmt.Sprintf("AC-%d", idx+1)
					if m := reGenericACPrefix.FindStringSubmatch(text); len(m) == 3 {
						id = normalizeACToken(m[1])
						text = strings.TrimSpace(m[2])
					}
					out = append(out, AcceptanceCriterion{
						ID:      formatACCanonical(storyID, id),
						StoryID: storyID,
						Title:   storyTitle,
						Text:    text,
						Source:  source,
					})
				case map[string]any:
					out = append(out, criterionFromMap(item, storyID, storyTitle, source, idx)...)
				}
			}
		}
	}
	return out
}

func criterionFromMap(item map[string]any, defaultStory, defaultTitle, source string, idx int) []AcceptanceCriterion {
	text := firstNonEmpty(stringVal(item["text"]), stringVal(item["description"]), stringVal(item["title"]))
	if text == "" {
		return nil
	}
	rawID := firstNonEmpty(stringVal(item["id"]), stringVal(item["acId"]))
	story := strings.ToUpper(firstNonEmpty(stringVal(item["storyId"]), defaultStory))
	parsedStory, parsedClause := splitStoryClause(rawID)
	if parsedStory != "" {
		story = parsedStory
	}
	if parsedClause == "" {
		parsedClause = fmt.Sprintf("AC-%d", idx+1)
	}
	return []AcceptanceCriterion{{
		ID:      formatACCanonical(story, normalizeACToken(parsedClause)),
		StoryID: story,
		Title:   firstNonEmpty(stringVal(item["title"]), defaultTitle),
		Text:    text,
		Source:  source,
	}}
}

// SyncFromEnv syncs Acceptance Criteria from Jira or Linear using environment variables.
func SyncFromEnv(ctx context.Context, httpClient *http.Client) ([]AcceptanceCriterion, error) {
	jiraURL := strings.TrimSpace(os.Getenv("ASSAY_JIRA_URL"))
	jiraToken := strings.TrimSpace(os.Getenv("ASSAY_JIRA_TOKEN"))
	if jiraURL != "" && jiraToken != "" {
		return SyncJira(
			ctx,
			jiraURL,
			strings.TrimSpace(os.Getenv("ASSAY_JIRA_EMAIL")),
			jiraToken,
			strings.TrimSpace(os.Getenv("ASSAY_JIRA_PROJECT")),
			httpClient,
		)
	}

	linearKey := strings.TrimSpace(os.Getenv("ASSAY_LINEAR_API_KEY"))
	if linearKey != "" {
		return SyncLinear(ctx, linearKey, strings.TrimSpace(os.Getenv("ASSAY_LINEAR_TEAM")), httpClient)
	}

	return nil, fmt.Errorf("--sync requires either ASSAY_JIRA_URL + ASSAY_JIRA_TOKEN or ASSAY_LINEAR_API_KEY")
}

// SyncJira queries Jira Cloud/Server issues via REST API v3 and parses their Acceptance Criteria.
func SyncJira(ctx context.Context, baseURL, email, token, projectKey string, client *http.Client) ([]AcceptanceCriterion, error) {
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if cleanBase == "" || strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("jira sync requires non-empty baseURL and token")
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	jql := "ORDER BY updated DESC"
	if strings.TrimSpace(projectKey) != "" {
		jql = fmt.Sprintf("project = %q ORDER BY updated DESC", strings.TrimSpace(projectKey))
	}
	endpoint := fmt.Sprintf("%s/rest/api/3/search/jql?jql=%s&maxResults=25&fields=summary,description", cleanBase, url.QueryEscape(jql))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(email) != "" {
		creds := base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(email) + ":" + token))
		req.Header.Set("Authorization", "Basic "+creds)
	} else {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jira request: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("jira API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	var decoded struct {
		Issues []struct {
			Key    string `json:"key"`
			Fields struct {
				Summary     string `json:"summary"`
				Description any    `json:"description"`
			} `json:"fields"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
		return nil, fmt.Errorf("decode jira response: %w", err)
	}

	var out []AcceptanceCriterion
	for _, issue := range decoded.Issues {
		storyID := strings.ToUpper(strings.TrimSpace(issue.Key))
		desc := extractJiraDescriptionText(issue.Fields.Description)
		parsed := ParseACDocument(desc, "jira:"+storyID)
		if len(parsed) == 0 && strings.TrimSpace(issue.Fields.Summary) != "" {
			parsed = []AcceptanceCriterion{{
				ID:      formatACCanonical(storyID, "AC-1"),
				StoryID: storyID,
				Title:   issue.Fields.Summary,
				Text:    issue.Fields.Summary,
				Source:  "jira:" + storyID,
			}}
		}
		for i := range parsed {
			if parsed[i].StoryID == "" {
				parsed[i].StoryID = storyID
				parsed[i].ID = formatACCanonical(storyID, parsed[i].ID)
			}
			if parsed[i].Title == "" {
				parsed[i].Title = issue.Fields.Summary
			}
		}
		out = append(out, parsed...)
	}
	return dedupeCriteria(out), nil
}

// SyncLinear queries Linear issues via GraphQL and extracts Acceptance Criteria entries.
func SyncLinear(ctx context.Context, apiKey, teamKey string, client *http.Client) ([]AcceptanceCriterion, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("linear sync requires non-empty apiKey")
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	query := `query AssayCoverageIssues($team: String) {
		issues(first: 25, filter: { team: { key: { eq: $team } } }) {
			nodes { identifier title description }
		}
	}`
	vars := map[string]any{}
	if strings.TrimSpace(teamKey) != "" {
		vars["team"] = strings.TrimSpace(teamKey)
	} else {
		query = `query AssayCoverageIssues { issues(first: 25) { nodes { identifier title description } } }`
	}
	payloadBytes, _ := json.Marshal(map[string]any{
		"query":     query,
		"variables": vars,
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.linear.app/graphql", bytes.NewReader(payloadBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", strings.TrimSpace(apiKey))
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("linear request: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("linear API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	var decoded struct {
		Data struct {
			Issues struct {
				Nodes []struct {
					Identifier  string `json:"identifier"`
					Title       string `json:"title"`
					Description string `json:"description"`
				} `json:"nodes"`
			} `json:"issues"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
		return nil, fmt.Errorf("decode linear response: %w", err)
	}

	var out []AcceptanceCriterion
	for _, node := range decoded.Data.Issues.Nodes {
		storyID := strings.ToUpper(strings.TrimSpace(node.Identifier))
		parsed := ParseACDocument(node.Description, "linear:"+storyID)
		if len(parsed) == 0 && strings.TrimSpace(node.Title) != "" {
			parsed = []AcceptanceCriterion{{
				ID:      formatACCanonical(storyID, "AC-1"),
				StoryID: storyID,
				Title:   node.Title,
				Text:    node.Title,
				Source:  "linear:" + storyID,
			}}
		}
		for i := range parsed {
			if parsed[i].StoryID == "" {
				parsed[i].StoryID = storyID
				parsed[i].ID = formatACCanonical(storyID, parsed[i].ID)
			}
			if parsed[i].Title == "" {
				parsed[i].Title = node.Title
			}
		}
		out = append(out, parsed...)
	}
	return dedupeCriteria(out), nil
}

func extractJiraDescriptionText(desc any) string {
	switch typed := desc.(type) {
	case string:
		return typed
	case map[string]any:
		var lines []string
		collectADFText(typed, &lines)
		return strings.Join(lines, "\n")
	default:
		return ""
	}
}

func collectADFText(node any, lines *[]string) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
		*lines = append(*lines, strings.TrimSpace(txt))
	}
	if content, ok := m["content"].([]any); ok {
		for _, child := range content {
			collectADFText(child, lines)
		}
	}
}

func dedupeCriteria(items []AcceptanceCriterion) []AcceptanceCriterion {
	seen := make(map[string]bool, len(items))
	var out []AcceptanceCriterion
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[strings.ToUpper(id)] {
			continue
		}
		seen[strings.ToUpper(id)] = true
		item.ID = id
		item.Text = strings.TrimSpace(item.Text)
		if item.Text == "" {
			item.Text = id
		}
		out = append(out, item)
	}
	return out
}

func formatACCanonical(storyID, clause string) string {
	story := strings.ToUpper(strings.TrimSpace(storyID))
	cleanClause := normalizeACToken(clause)
	if story == "" || strings.Contains(cleanClause, "#") || strings.HasPrefix(strings.ToUpper(cleanClause), story+"-") {
		return cleanClause
	}
	return story + "#" + cleanClause
}

func splitStoryClause(raw string) (story, clause string) {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if upper == "" {
		return "", ""
	}
	if idx := strings.Index(upper, "#"); idx > 0 {
		return upper[:idx], upper[idx+1:]
	}
	if m := regexp.MustCompile(`^([A-Z][A-Z0-9]+-\d+)-(AC[-_]?\d+)$`).FindStringSubmatch(upper); len(m) == 3 {
		return m[1], m[2]
	}
	return "", upper
}

func normalizeACToken(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	if strings.HasPrefix(s, "AC") && len(s) > 2 && s[2] != '-' {
		s = "AC-" + s[2:]
	}
	return s
}

func stringVal(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
