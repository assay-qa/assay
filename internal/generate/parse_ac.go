package generate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var (
	reExplicitACPrefix = regexp.MustCompile(`(?i)^(?:\[?\s*((?:[A-Z0-9]+-)?AC[-_]?\d+)\s*\]?)\s*[:\-–.]\s*(.+)$`)
	reBulletPrefix     = regexp.MustCompile(`^(?:[-*+]\s+|\d+[.)]\s+|\[[ xX]\]\s*)(.+)$`)
)

// ParseACs extracts structured ACItem records from pasted text, story JSON, or PR diff hunks.
func ParseACs(acText, storyID, prDiff string) []ACItem {
	trimmedText := strings.TrimSpace(acText)
	if trimmedText != "" {
		if jsonACs := tryParseStoryJSON(trimmedText); len(jsonACs) > 0 {
			return dedupeACItems(jsonACs)
		}
		if textACs := parseTextACLines(trimmedText); len(textACs) > 0 {
			return dedupeACItems(textACs)
		}
	}

	if strings.TrimSpace(prDiff) != "" {
		if diffACs := parsePRDiffACs(prDiff, storyID); len(diffACs) > 0 {
			return dedupeACItems(diffACs)
		}
	}

	return nil
}

func tryParseStoryJSON(raw string) []ACItem {
	if !strings.HasPrefix(raw, "{") && !strings.HasPrefix(raw, "[") {
		return nil
	}

	if strings.HasPrefix(raw, "[") {
		var strList []string
		if err := json.Unmarshal([]byte(raw), &strList); err == nil && len(strList) > 0 {
			out := make([]ACItem, 0, len(strList))
			for idx, s := range strList {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, ACItem{ID: fmt.Sprintf("AC-%d", idx+1), Text: t})
				}
			}
			return out
		}
		var objList []map[string]any
		if err := json.Unmarshal([]byte(raw), &objList); err == nil && len(objList) > 0 {
			return extractACObjects(objList)
		}
		return nil
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil
	}

	for _, key := range []string{"acs", "acceptanceCriteria", "acceptance_criteria", "criteria"} {
		val, ok := obj[key]
		if !ok {
			continue
		}
		switch typed := val.(type) {
		case string:
			if parsed := parseTextACLines(typed); len(parsed) > 0 {
				return parsed
			}
		case []any:
			var out []ACItem
			for idx, rawItem := range typed {
				switch item := rawItem.(type) {
				case string:
					if t := strings.TrimSpace(item); t != "" {
						id := fmt.Sprintf("AC-%d", idx+1)
						if m := reExplicitACPrefix.FindStringSubmatch(t); len(m) == 3 {
							id = normalizeACID(m[1])
							t = strings.TrimSpace(m[2])
						}
						out = append(out, ACItem{ID: id, Text: t})
					}
				case map[string]any:
					extracted := extractACObjects([]map[string]any{item})
					if len(extracted) > 0 {
						out = append(out, extracted...)
					}
				}
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	return nil
}

func extractACObjects(items []map[string]any) []ACItem {
	out := make([]ACItem, 0, len(items))
	for idx, obj := range items {
		id, _ := obj["id"].(string)
		if strings.TrimSpace(id) == "" {
			id, _ = obj["acId"].(string)
		}
		text, _ := obj["text"].(string)
		if strings.TrimSpace(text) == "" {
			text, _ = obj["description"].(string)
		}
		if strings.TrimSpace(text) == "" {
			text, _ = obj["title"].(string)
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if strings.TrimSpace(id) == "" {
			id = fmt.Sprintf("AC-%d", idx+1)
		}
		out = append(out, ACItem{
			ID:   normalizeACID(id),
			Text: strings.TrimSpace(text),
		})
	}
	return out
}

func parseTextACLines(raw string) []ACItem {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []ACItem
	var gherkinBuf []string
	seq := 1

	flushGherkin := func() {
		if len(gherkinBuf) == 0 {
			return
		}
		joined := strings.Join(gherkinBuf, " ")
		out = append(out, ACItem{
			ID:   fmt.Sprintf("AC-%d", seq),
			Text: strings.TrimSpace(joined),
		})
		seq++
		gherkinBuf = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			flushGherkin()
			continue
		}

		// Strip leading checkbox/bullet before checking explicit AC-N prefix.
		cleanLine := trimmed
		if m := reBulletPrefix.FindStringSubmatch(cleanLine); len(m) == 2 {
			cleanLine = strings.TrimSpace(m[1])
		}

		if m := reExplicitACPrefix.FindStringSubmatch(cleanLine); len(m) == 3 {
			flushGherkin()
			out = append(out, ACItem{
				ID:   normalizeACID(m[1]),
				Text: strings.TrimSpace(m[2]),
			})
			seq++
			continue
		}

		lower := strings.ToLower(cleanLine)
		if strings.HasPrefix(lower, "scenario:") {
			flushGherkin()
			rest := strings.TrimSpace(cleanLine[len("scenario:"):])
			if rest != "" {
				gherkinBuf = append(gherkinBuf, rest)
			}
			continue
		}
		if strings.HasPrefix(lower, "given ") || strings.HasPrefix(lower, "when ") ||
			strings.HasPrefix(lower, "then ") || strings.HasPrefix(lower, "and ") {
			gherkinBuf = append(gherkinBuf, cleanLine)
			continue
		}

		flushGherkin()
		if cleanLine != "" {
			out = append(out, ACItem{
				ID:   fmt.Sprintf("AC-%d", seq),
				Text: cleanLine,
			})
			seq++
		}
	}
	flushGherkin()
	return out
}

func parsePRDiffACs(prDiff, storyID string) []ACItem {
	lines := strings.Split(strings.ReplaceAll(prDiff, "\r\n", "\n"), "\n")
	var items []ACItem
	curFile := ""
	seq := 1

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "+++ b/"):
			curFile = strings.TrimSpace(strings.TrimPrefix(line, "+++ b/"))
		case strings.HasPrefix(line, "+++ "):
			f := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if f != "/dev/null" {
				curFile = f
			}
		case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			added := strings.TrimSpace(strings.TrimPrefix(line, "+"))
			if added == "" || strings.HasPrefix(added, "//") {
				continue
			}
			prefix := ""
			if curFile != "" {
				prefix = fmt.Sprintf("[%s] ", curFile)
			}
			id := fmt.Sprintf("AC-%d", seq)
			if strings.TrimSpace(storyID) != "" {
				id = fmt.Sprintf("%s-AC-%d", strings.TrimSpace(storyID), seq)
			}
			items = append(items, ACItem{
				ID:   normalizeACID(id),
				Text: fmt.Sprintf("%sVerify behavior introduced by: %s", prefix, truncateString(added, 140)),
			})
			seq++
			if len(items) >= 8 {
				return items
			}
		}
	}

	if len(items) == 0 && curFile != "" {
		items = append(items, ACItem{
			ID:   "AC-1",
			Text: fmt.Sprintf("Verify changes in %s pass end-to-end", curFile),
		})
	}
	return items
}

func normalizeACID(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	if strings.HasPrefix(s, "AC") && len(s) > 2 && s[2] != '-' {
		s = "AC-" + s[2:]
	}
	return s
}

func dedupeACItems(items []ACItem) []ACItem {
	seen := make(map[string]int, len(items))
	out := make([]ACItem, 0, len(items))
	for _, it := range items {
		text := strings.TrimSpace(it.Text)
		if text == "" {
			continue
		}
		id := strings.TrimSpace(it.ID)
		if id == "" {
			id = fmt.Sprintf("AC-%d", len(out)+1)
		}
		count := seen[id]
		seen[id] = count + 1
		if count > 0 {
			id = fmt.Sprintf("%s-%d", id, count+1)
		}
		out = append(out, ACItem{ID: id, Text: text})
	}
	return out
}

func truncateString(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
