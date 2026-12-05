package explore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/assay-qa/assay/internal/generate"
	"github.com/assay-qa/assay/internal/spec"
)

var reExploreSlug = regexp.MustCompile(`[^a-z0-9]+`)

type scoredRoute struct {
	route     DiscoveredRoute
	score     int
	priority  string
	rationale string
}

func buildCandidates(routes []DiscoveredRoute, origin string, req Request) ([]CandidateOutline, error) {
	if len(routes) == 0 {
		return nil, nil
	}

	scored := make([]scoredRoute, 0, len(routes))
	for _, rt := range routes {
		sc, reasons := scoreRoute(rt)
		prio := "low"
		switch {
		case sc >= 75:
			prio = "high"
		case sc >= 45:
			prio = "medium"
		}
		scored = append(scored, scoredRoute{
			route:     rt,
			score:     sc,
			priority:  prio,
			rationale: strings.Join(reasons, "; "),
		})
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if scored[i].route.Depth != scored[j].route.Depth {
			return scored[i].route.Depth < scored[j].route.Depth
		}
		return scored[i].route.Path < scored[j].route.Path
	})

	compileDrafts := req.CompileDrafts || strings.TrimSpace(req.OutDir) != ""
	outDir := strings.TrimSpace(req.OutDir)
	if outDir != "" {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return nil, fmt.Errorf("create --out-dir %s: %w", outDir, err)
		}
	}

	candidates := make([]CandidateOutline, 0, len(scored))
	for idx, sr := range scored {
		rank := idx + 1
		slug := exploreSlug(sr.route.Path, fmt.Sprintf("route-%d", rank))
		candID := fmt.Sprintf("exp_%s", strings.ReplaceAll(slug, "-", "_"))
		title := fmt.Sprintf("Explore %s critical path", sr.route.Path)
		outline := buildCandidateOutline(title, candID, sr.route)
		suggestedPath := filepath.ToSlash(filepath.Join("tests", fmt.Sprintf("explore-%s.assay.json", slug)))

		cand := CandidateOutline{
			ID:            candID,
			Rank:          rank,
			Priority:      sr.priority,
			Score:         sr.score,
			Title:         title,
			Route:         sr.route.Path,
			Rationale:     sr.rationale,
			Landmarks:     limitLandmarks(sr.route.Landmarks, 8),
			Outline:       outline,
			SuggestedPath: suggestedPath,
		}

		if compileDrafts {
			compiled, err := compileCandidateSpec(candID, title, origin, sr.route)
			if err != nil {
				return nil, fmt.Errorf("compile candidate spec for %s: %w", sr.route.URL, err)
			}
			rawJSON, err := json.MarshalIndent(compiled, "", "  ")
			if err != nil {
				return nil, fmt.Errorf("marshal candidate spec %s: %w", candID, err)
			}
			rawJSON = append(rawJSON, '\n')
			cand.Spec = compiled
			cand.SpecJSON = string(rawJSON)

			if outDir != "" {
				dest := filepath.Join(outDir, fmt.Sprintf("explore-%s.assay.json", slug))
				if err := writeAtomic(dest, rawJSON); err != nil {
					return nil, fmt.Errorf("write draft spec %s: %w", dest, err)
				}
				cand.WrittenPath = dest
			}
		}

		candidates = append(candidates, cand)
	}

	return candidates, nil
}

func scoreRoute(rt DiscoveredRoute) (int, []string) {
	score := 25 - rt.Depth*5
	if score < 10 {
		score = 10
	}
	var reasons []string
	reasons = append(reasons, fmt.Sprintf("depth=%d", rt.Depth))

	lowerPath := strings.ToLower(rt.Path)
	switch {
	case strings.Contains(lowerPath, "checkout") || strings.Contains(lowerPath, "cart") || strings.Contains(lowerPath, "pay"):
		score += 40
		reasons = append(reasons, "revenue/checkout route")
	case strings.Contains(lowerPath, "login") || strings.Contains(lowerPath, "auth") || strings.Contains(lowerPath, "signup"):
		score += 35
		reasons = append(reasons, "authentication boundary")
	case strings.Contains(lowerPath, "pricing") || strings.Contains(lowerPath, "billing") || strings.Contains(lowerPath, "account") || strings.Contains(lowerPath, "settings"):
		score += 25
		reasons = append(reasons, "account/billing surface")
	case rt.Depth == 0:
		score += 20
		reasons = append(reasons, "primary entry route")
	}

	formControls := 0
	buttons := 0
	for _, lm := range rt.Landmarks {
		switch lm.Role {
		case "textbox", "searchbox", "combobox", "checkbox", "radio":
			formControls++
		case "button", "link":
			buttons++
		}
	}
	if formControls > 0 {
		bonus := formControls * 10
		if bonus > 25 {
			bonus = 25
		}
		score += bonus
		reasons = append(reasons, fmt.Sprintf("%d form control(s)", formControls))
	}
	if len(rt.Landmarks) > 0 {
		bonus := len(rt.Landmarks) * 3
		if bonus > 15 {
			bonus = 15
		}
		score += bonus
		reasons = append(reasons, fmt.Sprintf("%d interactive landmark(s)", len(rt.Landmarks)))
	} else if buttons == 0 {
		reasons = append(reasons, "navigation landing check")
	}

	if score > 100 {
		score = 100
	}
	return score, reasons
}

func buildCandidateOutline(title, candID string, rt DiscoveredRoute) generate.TestOutline {
	steps := []generate.OutlineStep{
		{
			Intent: fmt.Sprintf("Open %s cleanly", rt.Path),
			Action: "open",
			Assertions: []spec.Assertion{
				{ID: "assert_url", Mode: "hard", Kind: "url_matches", Expected: "*" + stripQuery(rt.Path) + "*"},
				{ID: "assert_console", Mode: "hard", Kind: "console_zero_errors"},
			},
		},
	}
	for i, lm := range limitLandmarks(rt.Landmarks, 3) {
		hint := firstNonEmpty(lm.Name, lm.Label, lm.TestID, lm.Role)
		steps = append(steps, generate.OutlineStep{
			Intent:     fmt.Sprintf("Verify %s is visible", hint),
			Action:     "wait",
			TargetHint: hint,
			Assertions: []spec.Assertion{
				{ID: fmt.Sprintf("vis_%d", i+1), Mode: "hard", Kind: "visible"},
			},
		})
	}
	return generate.TestOutline{
		Title:  title,
		ACRefs: []string{strings.ToUpper(candID)},
		Steps:  steps,
	}
}

func compileCandidateSpec(candID, title, origin string, rt DiscoveredRoute) (*spec.TestSpec, error) {
	navTarget := "{{BASE_URL}}"
	if p := rt.Path; p != "" && p != "/" {
		navTarget = "{{BASE_URL}}" + p
	}
	urlGlob := "*"
	if cleanPath := stripQuery(rt.Path); cleanPath != "" && cleanPath != "/" {
		urlGlob = "*" + cleanPath + "*"
	}

	steps := make([]spec.Step, 0, 4)
	openStep := spec.Step{
		ID:           "step_1",
		Order:        1,
		Intent:       fmt.Sprintf("Open %s in read-only exploration draft", rt.Path),
		DriverTarget: "web",
		Action:       "open",
		Input:        &spec.StepInput{URL: navTarget},
		Assertions: []spec.Assertion{
			{ID: "a_url", Mode: "hard", Kind: "url_matches", Expected: urlGlob},
			{ID: "a_console", Mode: "hard", Kind: "console_zero_errors"},
			{ID: "a_page", Mode: "hard", Kind: "page_zero_errors"},
		},
	}
	steps = append(steps, openStep)

	order := 2
	for _, lm := range limitLandmarks(rt.Landmarks, 3) {
		tgt := locatorFromLandmark(lm)
		if tgt == nil {
			continue
		}
		label := firstNonEmpty(lm.Name, lm.Label, lm.TestID, lm.Placeholder, lm.Role, "element")
		steps = append(steps, spec.Step{
			ID:           fmt.Sprintf("step_%d", order),
			Order:        order,
			Intent:       fmt.Sprintf("Verify landmark %q is rendered and visible", label),
			DriverTarget: "web",
			Action:       "wait",
			Target:       tgt,
			Input:        &spec.StepInput{Value: "2000"},
			Assertions: []spec.Assertion{
				{ID: fmt.Sprintf("a_vis_%d", order), Mode: "hard", Kind: "visible", Target: tgt},
			},
		})
		order++
	}

	compiled := &spec.TestSpec{
		Schema:    "https://assay-qa.dev/schemas/test-spec.v1.json",
		SchemaVer: spec.SchemaVersionV1,
		ID:        candID,
		Title:     title,
		Driver:    "web",
		Metadata: &spec.Metadata{
			AuthoredBy:   "assay-explore",
			Tags:         []string{"explore", "prd-021"},
			ReadOnlySafe: true,
		},
		Environment: &spec.Environment{
			BaseURLVar:     "BASE_URL",
			AllowedDomains: allowedDomainFromOrigin(origin),
		},
		Steps: steps,
	}

	if err := generate.EnsureNoEphemeralLocators(compiled); err != nil {
		return nil, err
	}
	if verrs := spec.Validate(compiled); len(verrs) > 0 {
		return nil, fmt.Errorf("schema validation failed (%s): %s", verrs[0].Path, verrs[0].Message)
	}
	return compiled, nil
}

func locatorFromLandmark(lm Landmark) *spec.Target {
	var locs []spec.Locator
	if lm.TestID != "" {
		locs = append(locs, spec.Locator{By: "testid", Value: lm.TestID})
	}
	if lm.Role != "" && lm.Name != "" {
		locs = append(locs, spec.Locator{By: "role", Role: lm.Role, Name: lm.Name})
	}
	if lm.Label != "" {
		locs = append(locs, spec.Locator{By: "label", Value: lm.Label})
	}
	if lm.Placeholder != "" {
		locs = append(locs, spec.Locator{By: "placeholder", Value: lm.Placeholder})
	}
	if lm.Name != "" {
		locs = append(locs, spec.Locator{By: "text", Value: lm.Name})
	}
	if lm.CSS != "" {
		locs = append(locs, spec.Locator{By: "css", Value: lm.CSS})
	}
	if len(locs) == 0 {
		return nil
	}
	return &spec.Target{
		Primary:   locs[0],
		Fallbacks: locs[1:],
	}
}

func allowedDomainFromOrigin(origin string) []string {
	trimmed := strings.TrimSpace(origin)
	trimmed = strings.TrimPrefix(trimmed, "https://")
	trimmed = strings.TrimPrefix(trimmed, "http://")
	if idx := strings.IndexByte(trimmed, ':'); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if trimmed == "" {
		return nil
	}
	return []string{trimmed}
}

func limitLandmarks(items []Landmark, max int) []Landmark {
	if len(items) <= max {
		return items
	}
	return items[:max]
}

func stripQuery(p string) string {
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		return p[:idx]
	}
	return p
}

func exploreSlug(raw, fallback string) string {
	s := reExploreSlug.ReplaceAllString(strings.ToLower(stripQuery(raw)), "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return fallback
	}
	if len(s) > 36 {
		s = strings.Trim(s[:36], "-")
	}
	if s == "" {
		return fallback
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".assay-explore-*.tmp")
	if err != nil {
		return os.WriteFile(path, data, 0o644)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
