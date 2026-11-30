package driver

import (
	"fmt"
	"strings"

	"github.com/assay-qa/assay/internal/spec"
)

// NamedLocator pairs a target locator with its position label ("primary", "fallback[0]", ...).
type NamedLocator struct {
	Label   string
	Locator spec.Locator
}

// SnapshotRef represents an interactive accessibility node from `agent-browser snapshot -i --json`.
type SnapshotRef struct {
	ID   string
	Role string
	Name string
}

// LocatorChain returns the ordered primary + fallback locators for a Target (ADR-004).
func LocatorChain(t spec.Target) []NamedLocator {
	chain := make([]NamedLocator, 0, 1+len(t.Fallbacks))
	chain = append(chain, NamedLocator{Label: "primary", Locator: t.Primary})
	for i, fb := range t.Fallbacks {
		chain = append(chain, NamedLocator{
			Label:   fmt.Sprintf("fallback[%d]", i),
			Locator: fb,
		})
	}
	return chain
}

// LocatorToCSS translates CSS-compatible locators into direct selector strings for fast-path probes.
func LocatorToCSS(loc spec.Locator) (string, bool) {
	switch loc.By {
	case "testid":
		if loc.Value == "" {
			return "", false
		}
		return fmt.Sprintf(`[data-testid="%s"]`, escapeAttr(loc.Value)), true
	case "css":
		if loc.Value == "" {
			return "", false
		}
		return loc.Value, true
	case "placeholder":
		if loc.Value == "" {
			return "", false
		}
		return fmt.Sprintf(`[placeholder="%s"]`, escapeAttr(loc.Value)), true
	case "xpath":
		if loc.Value == "" {
			return "", false
		}
		if strings.HasPrefix(loc.Value, "xpath=") {
			return loc.Value, true
		}
		return "xpath=" + loc.Value, true
	case "hint":
		switch {
		case strings.HasPrefix(loc.Value, "id:"):
			id := strings.TrimPrefix(loc.Value, "id:")
			if id != "" {
				return "#" + id, true
			}
		case strings.HasPrefix(loc.Value, "testid:"):
			tid := strings.TrimPrefix(loc.Value, "testid:")
			if tid != "" {
				return fmt.Sprintf(`[data-testid="%s"]`, escapeAttr(tid)), true
			}
		case strings.HasPrefix(loc.Value, "css:"):
			sel := strings.TrimPrefix(loc.Value, "css:")
			if sel != "" {
				return sel, true
			}
		}
	}
	return "", false
}

func escapeAttr(v string) string {
	return strings.ReplaceAll(v, `"`, `\"`)
}

func parseSnapshotRefs(data map[string]any) []SnapshotRef {
	rawRefs, ok := data["refs"].(map[string]any)
	if !ok {
		return nil
	}
	refs := make([]SnapshotRef, 0, len(rawRefs))
	for id, rawInfo := range rawRefs {
		info, ok := rawInfo.(map[string]any)
		if !ok {
			continue
		}
		role, _ := info["role"].(string)
		name, _ := info["name"].(string)
		refs = append(refs, SnapshotRef{
			ID:   id,
			Role: role,
			Name: name,
		})
	}
	return refs
}

func matchRoleRef(refs []SnapshotRef, loc spec.Locator) (string, bool) {
	if loc.By != "role" {
		return "", false
	}
	wantRole := strings.ToLower(strings.TrimSpace(loc.Role))
	if wantRole == "" {
		return "", false
	}
	wantName := loc.Name
	exact := loc.Exact != nil && *loc.Exact

	for _, ref := range refs {
		if strings.ToLower(strings.TrimSpace(ref.Role)) != wantRole {
			continue
		}
		if wantName == "" {
			return formatRef(ref.ID), true
		}
		if exact {
			if ref.Name == wantName {
				return formatRef(ref.ID), true
			}
		} else if strings.Contains(strings.ToLower(ref.Name), strings.ToLower(wantName)) {
			return formatRef(ref.ID), true
		}
	}
	return "", false
}

func formatRef(id string) string {
	if strings.HasPrefix(id, "@") {
		return id
	}
	return "@" + id
}

func buildSelectorActionArgs(action, selector string, inputVal *string) ([]string, error) {
	act := strings.ToLower(strings.TrimSpace(action))
	switch act {
	case "click", "dblclick", "hover", "focus", "check", "uncheck", "scrollintoview":
		return []string{act, selector}, nil
	case "fill", "type":
		if inputVal == nil {
			return nil, fmt.Errorf("action %q requires an input value", action)
		}
		return []string{act, selector, "--", *inputVal}, nil
	case "select":
		if inputVal == nil {
			return nil, fmt.Errorf("action %q requires an input value", action)
		}
		return []string{act, selector, *inputVal}, nil
	case "wait":
		return []string{"wait", selector}, nil
	default:
		return nil, fmt.Errorf("unsupported selector action %q", action)
	}
}

func buildFindArgs(loc spec.Locator, action string, inputVal *string) ([]string, bool) {
	act := strings.ToLower(strings.TrimSpace(action))
	switch act {
	case "click", "dblclick", "hover", "focus", "check", "uncheck", "fill", "type", "select":
	default:
		return nil, false
	}

	args := []string{"find"}
	switch loc.By {
	case "role":
		if strings.TrimSpace(loc.Role) == "" {
			return nil, false
		}
		args = append(args, "role", loc.Role, act)
		if inputVal != nil && (act == "fill" || act == "type" || act == "select") {
			args = append(args, *inputVal)
		}
		if loc.Name != "" {
			args = append(args, "--name", loc.Name)
		}
		if loc.Exact != nil && *loc.Exact {
			args = append(args, "--exact")
		}
		return args, true
	case "label", "text", "placeholder", "testid":
		if loc.Value == "" {
			return nil, false
		}
		args = append(args, loc.By, loc.Value, act)
		if inputVal != nil && (act == "fill" || act == "type" || act == "select") {
			args = append(args, *inputVal)
		}
		if loc.Exact != nil && *loc.Exact {
			args = append(args, "--exact")
		}
		return args, true
	default:
		return nil, false
	}
}
