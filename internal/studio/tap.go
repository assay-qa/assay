package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strings"
	"sync"

	"github.com/assay-qa/assay/internal/spec"
)

// AXNode represents one interactive accessibility node captured out-of-band via `snapshot -i -c --json`.
type AXNode struct {
	Ref         string  `json:"ref"`
	Role        string  `json:"role"`
	Name        string  `json:"name,omitempty"`
	TestID      string  `json:"testId,omitempty"`
	Label       string  `json:"label,omitempty"`
	Placeholder string  `json:"placeholder,omitempty"`
	CSS         string  `json:"css,omitempty"`
	Hint        string  `json:"hint,omitempty"`
	IsSecret    bool    `json:"isSecret,omitempty"`
	X           float64 `json:"x,omitempty"`
	Y           float64 `json:"y,omitempty"`
	Width       float64 `json:"width,omitempty"`
	Height      float64 `json:"height,omitempty"`
}

// SnapshotProvider fetches the current interactive accessibility tree without injecting scripts into the target page.
type SnapshotProvider interface {
	InteractiveSnapshot(ctx context.Context) ([]AXNode, error)
}

// InputEvent captures a Studio viewport pointer or keyboard event sent over `/ws/studio/stream`.
type InputEvent struct {
	Kind string  `json:"kind"` // click | dblclick | fill | type | press | open
	X    float64 `json:"x,omitempty"`
	Y    float64 `json:"y,omitempty"`
	Ref  string  `json:"ref,omitempty"`
	Text string  `json:"text,omitempty"`
	Key  string  `json:"key,omitempty"`
	URL  string  `json:"url,omitempty"`
}

// AgentBrowserSnapshotProvider runs `agent-browser snapshot -i -c --json` out-of-band for live recording.
type AgentBrowserSnapshotProvider struct {
	Binary    string
	SessionID string
}

// InteractiveSnapshot executes `agent-browser --json snapshot -i -c` and normalizes refs into AXNode entries.
func (p *AgentBrowserSnapshotProvider) InteractiveSnapshot(ctx context.Context) ([]AXNode, error) {
	bin := strings.TrimSpace(p.Binary)
	if bin == "" {
		bin = "agent-browser"
	}
	args := []string{"--json"}
	if strings.TrimSpace(p.SessionID) != "" {
		args = append(args, "--session", strings.TrimSpace(p.SessionID))
	}
	args = append(args, "snapshot", "-i", "-c")

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agent-browser snapshot: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	var envelope struct {
		Success bool `json:"success"`
		Data    struct {
			Refs map[string]map[string]any `json:"refs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		return nil, fmt.Errorf("decode snapshot json: %w", err)
	}

	keys := make([]string, 0, len(envelope.Data.Refs))
	for k := range envelope.Data.Refs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	nodes := make([]AXNode, 0, len(keys))
	for _, id := range keys {
		raw := envelope.Data.Refs[id]
		role, _ := raw["role"].(string)
		name, _ := raw["name"].(string)
		testID, _ := raw["testId"].(string)
		if testID == "" {
			testID, _ = raw["testid"].(string)
		}
		label, _ := raw["label"].(string)
		placeholder, _ := raw["placeholder"].(string)
		css, _ := raw["css"].(string)
		hint, _ := raw["hint"].(string)
		node := AXNode{
			Ref:         normalizeRefID(id),
			Role:        strings.ToLower(strings.TrimSpace(role)),
			Name:        name,
			TestID:      testID,
			Label:       label,
			Placeholder: placeholder,
			CSS:         css,
			Hint:        hint,
		}
		if typ, _ := raw["type"].(string); strings.EqualFold(typ, "password") {
			node.IsSecret = true
		}
		if box, ok := raw["box"].(map[string]any); ok {
			node.X, _ = box["x"].(float64)
			node.Y, _ = box["y"].(float64)
			node.Width, _ = box["width"].(float64)
			node.Height, _ = box["height"].(float64)
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

// SnapshotTap correlates viewport events out-of-band against accessibility trees into durable assay.test.v1 steps (ADR-011).
type SnapshotTap struct {
	mu        sync.Mutex
	provider  SnapshotProvider
	recording bool
	steps     []spec.Step
}

// NewSnapshotTap creates an out-of-band recorder bound to provider (recording defaults to true).
func NewSnapshotTap(provider SnapshotProvider) *SnapshotTap {
	return &SnapshotTap{
		provider:  provider,
		recording: true,
	}
}

// Recording reports whether incoming pointer/keyboard events are compiled into steps.
func (t *SnapshotTap) Recording() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.recording
}

// SetRecording enables or pauses step recording.
func (t *SnapshotTap) SetRecording(enabled bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recording = enabled
}

// Steps returns a copy of recorded assay.test.v1 steps in sequence order.
func (t *SnapshotTap) Steps() []spec.Step {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]spec.Step, len(t.steps))
	copy(out, t.steps)
	return out
}

// Reset clears recorded steps.
func (t *SnapshotTap) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.steps = nil
}

// Correlate compiles ev against live accessibility nodes into a durable Step without emitting ephemeral @eN refs.
func (t *SnapshotTap) Correlate(ctx context.Context, ev InputEvent) (spec.Step, bool, error) {
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	if kind == "input" {
		kind = "fill"
	}

	if kind == "open" && strings.TrimSpace(ev.URL) != "" {
		t.mu.Lock()
		defer t.mu.Unlock()
		if !t.recording {
			return spec.Step{}, false, nil
		}
		order := len(t.steps) + 1
		st := spec.Step{
			ID:           fmt.Sprintf("step_%d", order),
			Order:        order,
			Intent:       fmt.Sprintf("Navigate to %s", strings.TrimSpace(ev.URL)),
			DriverTarget: "web",
			Action:       "open",
			Input:        &spec.StepInput{URL: strings.TrimSpace(ev.URL)},
		}
		t.steps = append(t.steps, st)
		return st, true, nil
	}

	t.mu.Lock()
	recording := t.recording
	prov := t.provider
	t.mu.Unlock()
	if !recording {
		return spec.Step{}, false, nil
	}

	var matched *AXNode
	if prov != nil {
		nodes, err := prov.InteractiveSnapshot(ctx)
		if err != nil {
			return spec.Step{}, false, err
		}
		matched = findMatchingAXNode(nodes, ev)
	}
	if matched == nil && kind != "press" {
		return spec.Step{}, false, nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.recording {
		return spec.Step{}, false, nil
	}

	order := len(t.steps) + 1
	st := spec.Step{
		ID:           fmt.Sprintf("step_%d", order),
		Order:        order,
		DriverTarget: "web",
		Action:       kind,
	}

	if matched != nil {
		tgt := compileDurableTarget(*matched)
		st.Target = &tgt
		st.Intent = synthesizeStepIntent(kind, *matched, ev)
		if kind == "fill" || kind == "type" {
			if isSecretNode(*matched) {
				st.Input = &spec.StepInput{
					SecretRef: "SECRET_INPUT",
					IsSecret:  true,
				}
			} else {
				st.Input = &spec.StepInput{
					Value:    ev.Text,
					IsSecret: false,
				}
			}
		}
	} else {
		key := strings.TrimSpace(ev.Key)
		if key == "" {
			key = ev.Text
		}
		st.Intent = fmt.Sprintf("Press %q key", key)
		st.Input = &spec.StepInput{Value: key}
	}

	t.steps = append(t.steps, st)
	return st, true, nil
}

func findMatchingAXNode(nodes []AXNode, ev InputEvent) *AXNode {
	if wantRef := normalizeRefID(ev.Ref); wantRef != "" {
		for i := range nodes {
			if normalizeRefID(nodes[i].Ref) == wantRef {
				return &nodes[i]
			}
		}
	}

	bestIdx := -1
	bestArea := math.MaxFloat64
	for i, n := range nodes {
		if n.Width <= 0 || n.Height <= 0 {
			continue
		}
		if ev.X >= n.X && ev.X <= n.X+n.Width && ev.Y >= n.Y && ev.Y <= n.Y+n.Height {
			area := n.Width * n.Height
			if area < bestArea {
				bestArea = area
				bestIdx = i
			}
		}
	}
	if bestIdx >= 0 {
		return &nodes[bestIdx]
	}
	return nil
}

func compileDurableTarget(n AXNode) spec.Target {
	chain := make([]spec.Locator, 0, 5)
	if tid := strings.TrimSpace(n.TestID); tid != "" {
		chain = append(chain, spec.Locator{By: "testid", Value: tid})
	}
	if role := strings.ToLower(strings.TrimSpace(n.Role)); role != "" {
		exact := n.Name != ""
		loc := spec.Locator{
			By:   "role",
			Role: role,
			Name: strings.TrimSpace(n.Name),
		}
		if exact {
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
	if hint := strings.TrimSpace(n.Hint); hint != "" {
		chain = append(chain, spec.Locator{By: "hint", Value: hint})
	}
	if css := strings.TrimSpace(n.CSS); css != "" {
		chain = append(chain, spec.Locator{By: "css", Value: css})
	}
	if len(chain) == 0 {
		chain = append(chain, spec.Locator{By: "text", Value: strings.TrimSpace(n.Name)})
	}

	out := spec.Target{Primary: chain[0]}
	if len(chain) > 1 {
		out.Fallbacks = chain[1:]
	}
	return out
}

func synthesizeStepIntent(action string, n AXNode, ev InputEvent) string {
	label := firstNonEmptyStr(n.Label, n.Name, n.Placeholder, n.TestID, n.Role, "element")
	switch action {
	case "fill", "type":
		if isSecretNode(n) {
			return fmt.Sprintf("Enter masked secret into %q", label)
		}
		return fmt.Sprintf("Enter %q into %q", ev.Text, label)
	case "dblclick":
		return fmt.Sprintf("Double-click %s %q", n.Role, label)
	default:
		return fmt.Sprintf("%s %s %q", capitalizeWord(action), n.Role, label)
	}
}

func isSecretNode(n AXNode) bool {
	if n.IsSecret {
		return true
	}
	combined := strings.ToLower(n.Name + " " + n.Label + " " + n.Placeholder + " " + n.TestID)
	return strings.Contains(combined, "password") ||
		strings.Contains(combined, "secret") ||
		strings.Contains(combined, "api key") ||
		strings.Contains(combined, "token")
}

func normalizeRefID(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "@") {
		return s
	}
	return "@" + s
}

func capitalizeWord(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
