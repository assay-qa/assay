package generate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/assay-qa/assay/internal/spec"
)

var (
	reEphemeralExact    = regexp.MustCompile(`(?i)^@?(?:snap:)?e\d+$`)
	reEphemeralEmbedded = regexp.MustCompile(`(?i)(?:^|[\s=\[])@(?:snap:)?e\d+\b`)
	reSnapshotLine      = regexp.MustCompile(`^\s*-?\s*([a-zA-Z0-9_-]+)\s*(?:"([^"]*)")?\s*(.*)$`)
	reBracketAttr       = regexp.MustCompile(`\[([a-zA-Z0-9_-]+)=([^\]]+)\]`)
	reWordToken         = regexp.MustCompile(`[a-z0-9]+`)

	validLocatorStrategies = map[string]bool{
		"testid":            true,
		"role":              true,
		"label":             true,
		"placeholder":       true,
		"native_id":         true,
		"desktop_role_name": true,
		"hint":              true,
		"css":               true,
		"xpath":             true,
		"text":              true,
	}
)

// ParseCompactSnapshot decodes either agent-browser `--json snapshot -i -c` envelopes or plain AX text snapshots.
func ParseCompactSnapshot(raw string) []SnapshotNode {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if nodes := parseSnapshotJSON(trimmed); len(nodes) > 0 {
			return nodes
		}
	}
	return parseSnapshotTextLines(trimmed)
}

func parseSnapshotJSON(trimmed string) []SnapshotNode {
	if strings.HasPrefix(trimmed, "[") {
		var list []map[string]any
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil
		}
		return nodesFromMapSlice(list)
	}

	var envelope map[string]any
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return nil
	}

	byRef := make(map[string]SnapshotNode)
	order := make([]string, 0)
	upsert := func(n SnapshotNode) {
		n.Ref = normalizeSnapshotRef(n.Ref)
		n.Role = strings.ToLower(strings.TrimSpace(n.Role))
		if n.Ref == "" && n.Role == "" && n.Name == "" && n.TestID == "" {
			return
		}
		key := n.Ref
		if key == "" {
			key = fmt.Sprintf("_anon_%d", len(order))
		}
		if existing, exists := byRef[key]; exists {
			byRef[key] = mergeSnapshotNodes(existing, n)
			return
		}
		byRef[key] = n
		order = append(order, key)
	}

	var containers []map[string]any
	if dataMap, ok := envelope["data"].(map[string]any); ok {
		containers = append(containers, dataMap)
	}
	containers = append(containers, envelope)

	for _, c := range containers {
		if refsMap, ok := c["refs"].(map[string]any); ok {
			keys := make([]string, 0, len(refsMap))
			for k := range refsMap {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, id := range keys {
				rawMap, ok := refsMap[id].(map[string]any)
				if !ok {
					continue
				}
				n := nodeFromMap(id, rawMap)
				upsert(n)
			}
		}
		if rawNodes, ok := c["nodes"].([]any); ok {
			for _, rn := range rawNodes {
				if m, ok := rn.(map[string]any); ok {
					upsert(nodeFromMap("", m))
				}
			}
		}
		if snapText, ok := c["snapshot"].(string); ok && strings.TrimSpace(snapText) != "" {
			for _, lineNode := range parseSnapshotTextLines(snapText) {
				upsert(lineNode)
			}
		}
	}

	out := make([]SnapshotNode, 0, len(order))
	for _, key := range order {
		out = append(out, byRef[key])
	}
	return out
}

func nodesFromMapSlice(list []map[string]any) []SnapshotNode {
	out := make([]SnapshotNode, 0, len(list))
	for _, item := range list {
		n := nodeFromMap("", item)
		if n.Ref != "" || n.Role != "" || n.Name != "" || n.TestID != "" {
			out = append(out, n)
		}
	}
	return out
}

func nodeFromMap(defaultRef string, raw map[string]any) SnapshotNode {
	ref := firstNonEmptyString(stringField(raw, "ref"), stringField(raw, "id"), defaultRef)
	testID := firstNonEmptyString(stringField(raw, "testId"), stringField(raw, "testid"), stringField(raw, "dataTestId"))
	secret := false
	if b, ok := raw["isSecret"].(bool); ok {
		secret = b
	}
	if typ := stringField(raw, "type"); strings.EqualFold(typ, "password") {
		secret = true
	}
	return SnapshotNode{
		Ref:         normalizeSnapshotRef(ref),
		Role:        strings.ToLower(stringField(raw, "role")),
		Name:        stringField(raw, "name"),
		TestID:      testID,
		Label:       stringField(raw, "label"),
		Placeholder: stringField(raw, "placeholder"),
		CSS:         stringField(raw, "css"),
		Hint:        stringField(raw, "hint"),
		IsSecret:    secret,
	}
}

func mergeSnapshotNodes(a, b SnapshotNode) SnapshotNode {
	a.Ref = firstNonEmptyString(a.Ref, b.Ref)
	a.Role = firstNonEmptyString(a.Role, b.Role)
	a.Name = firstNonEmptyString(a.Name, b.Name)
	a.TestID = firstNonEmptyString(a.TestID, b.TestID)
	a.Label = firstNonEmptyString(a.Label, b.Label)
	a.Placeholder = firstNonEmptyString(a.Placeholder, b.Placeholder)
	a.CSS = firstNonEmptyString(a.CSS, b.CSS)
	a.Hint = firstNonEmptyString(a.Hint, b.Hint)
	a.IsSecret = a.IsSecret || b.IsSecret
	return a
}

func parseSnapshotTextLines(raw string) []SnapshotNode {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []SnapshotNode
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		m := reSnapshotLine.FindStringSubmatch(trimmed)
		if len(m) != 4 {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(m[1]))
		name := strings.TrimSpace(m[2])
		attrsPart := m[3]

		node := SnapshotNode{
			Role: role,
			Name: name,
		}
		for _, attr := range reBracketAttr.FindAllStringSubmatch(attrsPart, -1) {
			if len(attr) != 3 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(attr[1]))
			v := strings.Trim(strings.TrimSpace(attr[2]), `"'`)
			switch k {
			case "ref":
				node.Ref = normalizeSnapshotRef(v)
			case "testid", "data-testid":
				node.TestID = v
			case "label":
				node.Label = v
			case "placeholder":
				node.Placeholder = v
			case "css":
				node.CSS = v
			case "hint":
				node.Hint = v
			case "type":
				if strings.EqualFold(v, "password") {
					node.IsSecret = true
				}
			}
		}
		if node.Ref == "" && node.TestID == "" && node.Name == "" {
			continue
		}
		out = append(out, node)
	}
	return out
}

// IsEphemeralLocator detects raw @eN / @snap:eN references or unsupported locator strategies.
func IsEphemeralLocator(loc spec.Locator) bool {
	by := strings.ToLower(strings.TrimSpace(loc.By))
	if by == "" || by == "ref" || !validLocatorStrategies[by] {
		return true
	}
	for _, field := range []string{loc.Value, loc.Name, loc.Role} {
		trimmed := strings.TrimSpace(field)
		if trimmed == "" {
			continue
		}
		if reEphemeralExact.MatchString(trimmed) || reEphemeralEmbedded.MatchString(trimmed) {
			return true
		}
	}
	return false
}

// CompileDurableTarget builds an ordered ADR-004 locator chain from a SnapshotNode without @eN refs.
func CompileDurableTarget(n SnapshotNode) spec.Target {
	chain := make([]spec.Locator, 0, 6)
	if tid := strings.TrimSpace(n.TestID); tid != "" {
		chain = append(chain, spec.Locator{By: "testid", Value: tid})
	}
	if role := strings.ToLower(strings.TrimSpace(n.Role)); role != "" {
		loc := spec.Locator{
			By:   "role",
			Role: role,
			Name: strings.TrimSpace(n.Name),
		}
		if loc.Name != "" {
			exact := true
			loc.Exact = &exact
		}
		chain = append(chain, loc)
	}
	if lbl := strings.TrimSpace(n.Label); lbl != "" {
		chain = append(chain, spec.Locator{By: "label", Value: lbl})
	}
	if ph := strings.TrimSpace(n.Placeholder); ph != "" {
		chain = append(chain, spec.Locator{By: "placeholder", Value: ph})
	}
	if hint := strings.TrimSpace(n.Hint); hint != "" && !reEphemeralExact.MatchString(hint) && !reEphemeralEmbedded.MatchString(hint) {
		chain = append(chain, spec.Locator{By: "hint", Value: hint})
	}
	if css := strings.TrimSpace(n.CSS); css != "" && !reEphemeralEmbedded.MatchString(css) {
		chain = append(chain, spec.Locator{By: "css", Value: css})
	}
	if len(chain) == 0 && strings.TrimSpace(n.Name) != "" {
		chain = append(chain, spec.Locator{By: "text", Value: strings.TrimSpace(n.Name)})
	}

	if len(chain) == 0 {
		return spec.Target{}
	}
	out := spec.Target{Primary: chain[0]}
	if len(chain) > 1 {
		out.Fallbacks = chain[1:]
	}
	return out
}

// MatchSnapshotNode matches a hint/intent/action against captured accessibility nodes.
func MatchSnapshotNode(hint, intent, action string, nodes []SnapshotNode) *SnapshotNode {
	if len(nodes) == 0 {
		return nil
	}

	if ref := extractRefToken(hint); ref != "" {
		for i := range nodes {
			if normalizeSnapshotRef(nodes[i].Ref) == ref {
				return &nodes[i]
			}
		}
	}

	query := strings.ToLower(strings.TrimSpace(hint + " " + intent))
	queryTokens := tokenizeWords(query)
	act := strings.ToLower(strings.TrimSpace(action))

	bestIdx := -1
	bestScore := 0

	for i, n := range nodes {
		score := 0
		labelFields := []string{n.TestID, n.Name, n.Label, n.Placeholder}
		for _, lf := range labelFields {
			lower := strings.ToLower(strings.TrimSpace(lf))
			if lower == "" {
				continue
			}
			if hint != "" && strings.EqualFold(strings.TrimSpace(hint), lf) {
				score += 50
			} else if strings.Contains(query, lower) {
				score += 20
			}
		}

		nodeTokens := tokenizeWords(strings.ToLower(strings.Join([]string{n.Name, n.Label, n.Placeholder, n.TestID, n.Role}, " ")))
		tokenSet := make(map[string]bool, len(nodeTokens))
		for _, t := range nodeTokens {
			tokenSet[t] = true
		}
		for _, qt := range queryTokens {
			if tokenSet[qt] {
				score += 8
			}
		}

		switch act {
		case "fill", "type":
			if n.Role == "textbox" || n.Role == "input" || n.Role == "searchbox" || n.Role == "combobox" {
				score += 4
			}
		case "click", "dblclick":
			if n.Role == "button" || n.Role == "link" || n.Role == "menuitem" || n.Role == "checkbox" || n.Role == "tab" {
				score += 4
			}
		}

		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}

	if bestIdx >= 0 && bestScore > 0 {
		return &nodes[bestIdx]
	}
	return nil
}

// SanitizeLocatorChain strips/resolves raw @eN refs into durable ADR-004 locator chains or rejects unresolvable refs.
func SanitizeLocatorChain(
	primary spec.Locator,
	fallbacks []spec.Locator,
	nodes []SnapshotNode,
	hint, intent, action string,
) (spec.Target, error) {
	allInputs := append([]spec.Locator{primary}, fallbacks...)
	sawEphemeral := false
	resolvedNode := (*SnapshotNode)(nil)
	durable := make([]spec.Locator, 0, len(allInputs)+4)

	for _, loc := range allInputs {
		if IsEphemeralLocator(loc) {
			sawEphemeral = true
			if n := findNodeForEphemeralLocator(loc, nodes); n != nil {
				if resolvedNode == nil {
					resolvedNode = n
				}
				compiled := CompileDurableTarget(*n)
				if hasValidDurableSelector(compiled.Primary) {
					durable = append(durable, compiled.Primary)
					durable = append(durable, compiled.Fallbacks...)
				}
			}
			continue
		}
		if hasValidDurableSelector(loc) {
			durable = append(durable, normalizeLocator(loc))
		}
	}

	if len(durable) == 0 {
		if sawEphemeral {
			return spec.Target{}, &Error{
				Code:    ErrCodeEphemeralLocator,
				Message: fmt.Sprintf("unable to resolve ephemeral @eN locator %q against captured snapshot nodes", locatorSummary(primary)),
			}
		}
		if matched := MatchSnapshotNode(hint, intent, action, nodes); matched != nil {
			resolvedNode = matched
			compiled := CompileDurableTarget(*matched)
			if hasValidDurableSelector(compiled.Primary) {
				durable = append(durable, compiled.Primary)
				durable = append(durable, compiled.Fallbacks...)
			}
		}
	} else if resolvedNode != nil {
		compiled := CompileDurableTarget(*resolvedNode)
		if hasValidDurableSelector(compiled.Primary) {
			durable = append(durable, compiled.Primary)
			durable = append(durable, compiled.Fallbacks...)
		}
	} else if matched := MatchSnapshotNode(hint, intent, action, nodes); matched != nil {
		compiled := CompileDurableTarget(*matched)
		if hasValidDurableSelector(compiled.Primary) {
			durable = append(durable, compiled.Primary)
			durable = append(durable, compiled.Fallbacks...)
		}
	}

	if len(durable) == 0 && strings.TrimSpace(hint) != "" {
		if hLoc, ok := durableLocatorFromHint(hint); ok {
			durable = append(durable, hLoc)
		}
	}

	deduped := dedupeLocators(durable)
	if len(deduped) == 0 {
		return spec.Target{}, &Error{
			Code:    ErrCodeEphemeralLocator,
			Message: "compiled target has no durable ADR-004 locator",
		}
	}

	out := spec.Target{Primary: deduped[0]}
	if len(deduped) > 1 {
		out.Fallbacks = deduped[1:]
	}
	return out, nil
}

// EnsureNoEphemeralLocators verifies every step and assertion target in s contains only valid durable locators.
func EnsureNoEphemeralLocators(s *spec.TestSpec) error {
	if s == nil {
		return &Error{Code: ErrCodeInvalidSpec, Message: "spec cannot be nil"}
	}
	checkTarget := func(scope string, t *spec.Target) error {
		if t == nil {
			return nil
		}
		if IsEphemeralLocator(t.Primary) {
			return &Error{
				Code:    ErrCodeEphemeralLocator,
				Message: fmt.Sprintf("%s primary locator uses ephemeral or invalid selector (%s=%q)", scope, t.Primary.By, t.Primary.Value),
			}
		}
		for idx, fb := range t.Fallbacks {
			if IsEphemeralLocator(fb) {
				return &Error{
					Code:    ErrCodeEphemeralLocator,
					Message: fmt.Sprintf("%s fallback[%d] uses ephemeral or invalid selector (%s=%q)", scope, idx, fb.By, fb.Value),
				}
			}
		}
		return nil
	}

	for i, st := range s.Steps {
		if err := checkTarget(fmt.Sprintf("step[%d](%s)", i, st.ID), st.Target); err != nil {
			return err
		}
		for j, a := range st.Assertions {
			if err := checkTarget(fmt.Sprintf("step[%d](%s).assertions[%d]", i, st.ID, j), a.Target); err != nil {
				return err
			}
		}
	}
	return nil
}

func findNodeForEphemeralLocator(loc spec.Locator, nodes []SnapshotNode) *SnapshotNode {
	for _, candidate := range []string{loc.Value, loc.Name, loc.Role} {
		if ref := extractRefToken(candidate); ref != "" {
			for i := range nodes {
				if normalizeSnapshotRef(nodes[i].Ref) == ref {
					return &nodes[i]
				}
			}
		}
	}
	return nil
}

func hasValidDurableSelector(loc spec.Locator) bool {
	if IsEphemeralLocator(loc) {
		return false
	}
	by := strings.ToLower(strings.TrimSpace(loc.By))
	switch by {
	case "role":
		return strings.TrimSpace(loc.Role) != ""
	case "desktop_role_name":
		return strings.TrimSpace(loc.Role) != "" || strings.TrimSpace(loc.Value) != "" || strings.TrimSpace(loc.Name) != ""
	default:
		return strings.TrimSpace(loc.Value) != ""
	}
}

func normalizeLocator(loc spec.Locator) spec.Locator {
	loc.By = strings.ToLower(strings.TrimSpace(loc.By))
	loc.Value = strings.TrimSpace(loc.Value)
	loc.Role = strings.ToLower(strings.TrimSpace(loc.Role))
	loc.Name = strings.TrimSpace(loc.Name)
	return loc
}

func dedupeLocators(locs []spec.Locator) []spec.Locator {
	seen := make(map[string]bool, len(locs))
	out := make([]spec.Locator, 0, len(locs))
	for _, loc := range locs {
		norm := normalizeLocator(loc)
		key := fmt.Sprintf("%s|%s|%s|%s", norm.By, norm.Role, norm.Name, norm.Value)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, norm)
	}
	return out
}

func durableLocatorFromHint(hint string) (spec.Locator, bool) {
	trimmed := strings.TrimSpace(hint)
	if trimmed == "" || reEphemeralExact.MatchString(trimmed) || reEphemeralEmbedded.MatchString(trimmed) {
		return spec.Locator{}, false
	}
	switch {
	case strings.HasPrefix(trimmed, "testid:"):
		v := strings.TrimSpace(strings.TrimPrefix(trimmed, "testid:"))
		if v != "" {
			return spec.Locator{By: "testid", Value: v}, true
		}
	case strings.HasPrefix(trimmed, "id:"):
		v := strings.TrimSpace(strings.TrimPrefix(trimmed, "id:"))
		if v != "" {
			return spec.Locator{By: "hint", Value: "id:" + v}, true
		}
	case strings.HasPrefix(trimmed, "#"), strings.HasPrefix(trimmed, "."):
		return spec.Locator{By: "css", Value: trimmed}, true
	default:
		return spec.Locator{By: "text", Value: trimmed}, true
	}
	return spec.Locator{}, false
}

func extractRefToken(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if idx := strings.Index(strings.ToLower(trimmed), "ref="); idx >= 0 {
		rest := trimmed[idx+4:]
		fields := strings.FieldsFunc(rest, func(r rune) bool {
			return r == ']' || r == ' ' || r == ',' || r == ')' || r == '"'
		})
		if len(fields) > 0 {
			trimmed = fields[0]
		}
	}
	if reEphemeralExact.MatchString(trimmed) {
		return normalizeSnapshotRef(trimmed)
	}
	if m := reEphemeralEmbedded.FindString(trimmed); m != "" {
		cleaned := strings.TrimSpace(strings.TrimLeft(m, "=["))
		return normalizeSnapshotRef(cleaned)
	}
	return ""
}

func normalizeSnapshotRef(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "@")
	if strings.HasPrefix(strings.ToLower(s), "snap:") {
		s = s[len("snap:"):]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return "@" + strings.ToLower(s)
}

func locatorSummary(loc spec.Locator) string {
	return fmt.Sprintf("by=%s,value=%s,name=%s", loc.By, loc.Value, loc.Name)
}

func tokenizeWords(s string) []string {
	return reWordToken.FindAllString(s, -1)
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
