package heal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/assay-qa/assay/internal/spec"
)

// ApplyJSONPatch applies RFC 6902 operations (replace, add, remove) to raw JSON without mutating the input slice.
func ApplyJSONPatch(origJSON []byte, ops []JSONPatchOp) ([]byte, error) {
	if len(ops) == 0 {
		return nil, fmt.Errorf("json patch ops must be non-empty")
	}

	root, err := decodeJSONAny(origJSON)
	if err != nil {
		return nil, fmt.Errorf("decode original JSON: %w", err)
	}

	for i, op := range ops {
		tokens, err := parseJSONPointer(op.Path)
		if err != nil {
			return nil, fmt.Errorf("op[%d]: %w", i, err)
		}
		var val any
		if op.Op == "replace" || op.Op == "add" {
			val, err = normalizePatchValue(op.Value)
			if err != nil {
				return nil, fmt.Errorf("op[%d].value: %w", i, err)
			}
		}
		root, err = applySingleOp(root, op.Op, tokens, val)
		if err != nil {
			return nil, fmt.Errorf("op[%d] (%s %s): %w", i, op.Op, op.Path, err)
		}
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal patched JSON: %w", err)
	}
	return append(out, '\n'), nil
}

// ApplyJSONPatchToSpec applies ops to a canonically formatted TestSpec, validates the resulting AST,
// and returns the patched spec, canonical JSON bytes, and unified Git diff.
func ApplyJSONPatchToSpec(orig *spec.TestSpec, ops []JSONPatchOp, specDisplayName string) (*spec.TestSpec, []byte, string, error) {
	if orig == nil {
		return nil, nil, "", fmt.Errorf("original spec cannot be nil")
	}
	origCanonical, err := marshalCanonicalSpec(orig)
	if err != nil {
		return nil, nil, "", fmt.Errorf("marshal original spec: %w", err)
	}

	patchedRaw, err := ApplyJSONPatch(origCanonical, ops)
	if err != nil {
		return nil, nil, "", err
	}

	var patched spec.TestSpec
	dec := json.NewDecoder(bytes.NewReader(patchedRaw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&patched); err != nil {
		return nil, nil, "", fmt.Errorf("patched spec JSON invalid: %w", err)
	}
	if err := spec.Validate(&patched); len(err) > 0 {
		return nil, nil, "", fmt.Errorf("patched spec failed assay.test.v1 validation: %s", err[0].Error())
	}

	patchedCanonical, err := marshalCanonicalSpec(&patched)
	if err != nil {
		return nil, nil, "", fmt.Errorf("marshal patched spec: %w", err)
	}

	name := strings.TrimSpace(specDisplayName)
	if name == "" {
		name = orig.ID + ".assay.json"
	}
	diff := UnifiedDiff(name, name, string(origCanonical), string(patchedCanonical))
	return &patched, patchedCanonical, diff, nil
}

func marshalCanonicalSpec(s *spec.TestSpec) ([]byte, error) {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func decodeJSONAny(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func normalizePatchValue(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return decodeJSONAny(b)
}

func parseJSONPointer(path string) ([]string, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("invalid RFC 6901 JSON pointer %q (must start with '/')", path)
	}
	rawParts := strings.Split(path[1:], "/")
	tokens := make([]string, len(rawParts))
	for i, part := range rawParts {
		if strings.Contains(part, "~") {
			for idx := 0; idx < len(part); idx++ {
				if part[idx] == '~' {
					if idx+1 >= len(part) || (part[idx+1] != '0' && part[idx+1] != '1') {
						return nil, fmt.Errorf("invalid escape sequence in pointer %q", path)
					}
					idx++
				}
			}
		}
		// RFC 6901 §4: decode ~1 before ~0 so ~01 becomes ~1.
		p := strings.ReplaceAll(part, "~1", "/")
		p = strings.ReplaceAll(p, "~0", "~")
		tokens[i] = p
	}
	return tokens, nil
}

func applySingleOp(root any, op string, tokens []string, val any) (any, error) {
	switch op {
	case "replace", "add", "remove":
	default:
		return nil, fmt.Errorf("unsupported JSON patch op %q", op)
	}

	parent := root
	for i := 0; i < len(tokens)-1; i++ {
		tok := tokens[i]
		switch cur := parent.(type) {
		case map[string]any:
			next, ok := cur[tok]
			if !ok {
				return nil, fmt.Errorf("missing object key %q", tok)
			}
			parent = next
		case []any:
			idx, err := parseArrayIndex(tok, len(cur), false)
			if err != nil {
				return nil, err
			}
			parent = cur[idx]
		default:
			return nil, fmt.Errorf("cannot traverse non-container at %q", tok)
		}
	}

	last := tokens[len(tokens)-1]
	switch cur := parent.(type) {
	case map[string]any:
		switch op {
		case "replace":
			if _, ok := cur[last]; !ok {
				return nil, fmt.Errorf("replace target key %q does not exist", last)
			}
			cur[last] = val
		case "add":
			cur[last] = val
		case "remove":
			if _, ok := cur[last]; !ok {
				return nil, fmt.Errorf("remove target key %q does not exist", last)
			}
			delete(cur, last)
		}
		return root, nil

	case []any:
		var newArr []any
		switch op {
		case "replace":
			idx, err := parseArrayIndex(last, len(cur), false)
			if err != nil {
				return nil, err
			}
			cur[idx] = val
			newArr = cur
		case "add":
			idx, err := parseArrayIndex(last, len(cur), true)
			if err != nil {
				return nil, err
			}
			newArr = make([]any, 0, len(cur)+1)
			newArr = append(newArr, cur[:idx]...)
			newArr = append(newArr, val)
			newArr = append(newArr, cur[idx:]...)
		case "remove":
			idx, err := parseArrayIndex(last, len(cur), false)
			if err != nil {
				return nil, err
			}
			newArr = make([]any, 0, len(cur)-1)
			newArr = append(newArr, cur[:idx]...)
			newArr = append(newArr, cur[idx+1:]...)
		}
		return setAtPath(root, tokens[:len(tokens)-1], newArr)

	default:
		return nil, fmt.Errorf("target parent at %q is not an object or array", last)
	}
}

func setAtPath(root any, parentTokens []string, replacement any) (any, error) {
	if len(parentTokens) == 0 {
		return replacement, nil
	}
	cur := root
	for i := 0; i < len(parentTokens)-1; i++ {
		tok := parentTokens[i]
		switch node := cur.(type) {
		case map[string]any:
			cur = node[tok]
		case []any:
			idx, err := parseArrayIndex(tok, len(node), false)
			if err != nil {
				return nil, err
			}
			cur = node[idx]
		}
	}
	last := parentTokens[len(parentTokens)-1]
	switch node := cur.(type) {
	case map[string]any:
		node[last] = replacement
	case []any:
		idx, err := parseArrayIndex(last, len(node), false)
		if err != nil {
			return nil, err
		}
		node[idx] = replacement
	default:
		return nil, fmt.Errorf("unexpected parent container type")
	}
	return root, nil
}

func parseArrayIndex(tok string, length int, allowEnd bool) (int, error) {
	if allowEnd && tok == "-" {
		return length, nil
	}
	if tok == "" || (len(tok) > 1 && tok[0] == '0') {
		return 0, fmt.Errorf("invalid array index %q", tok)
	}
	idx, err := strconv.Atoi(tok)
	if err != nil || idx < 0 {
		return 0, fmt.Errorf("invalid array index %q", tok)
	}
	if allowEnd {
		if idx > length {
			return 0, fmt.Errorf("array index %d out of bounds for add (len=%d)", idx, length)
		}
	} else if idx >= length {
		return 0, fmt.Errorf("array index %d out of bounds (len=%d)", idx, length)
	}
	return idx, nil
}

type diffKind uint8

const (
	diffEqual diffKind = iota
	diffDelete
	diffInsert
)

type diffOp struct {
	kind diffKind
	line string
	oldN int
	newN int
}

// UnifiedDiff produces a standard Git-style unified diff with 3 lines of context.
func UnifiedDiff(fromName, toName, origText, patchedText string) string {
	if origText == patchedText {
		return ""
	}
	a := splitLinesNoTrailingEmpty(origText)
	b := splitLinesNoTrailingEmpty(patchedText)
	ops := lcsDiff(a, b)
	if len(ops) == 0 {
		return ""
	}

	const ctxLines = 3
	type span struct{ start, end int }
	var hunks []span
	for i, op := range ops {
		if op.kind == diffEqual {
			continue
		}
		s := i - ctxLines
		if s < 0 {
			s = 0
		}
		e := i + ctxLines
		if e >= len(ops) {
			e = len(ops) - 1
		}
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end+1 {
			hunks[len(hunks)-1].end = e
		} else {
			hunks = append(hunks, span{start: s, end: e})
		}
	}
	if len(hunks) == 0 {
		return ""
	}

	var buf strings.Builder
	fmt.Fprintf(&buf, "--- a/%s\n+++ b/%s\n", fromName, toName)
	for _, h := range hunks {
		var oldStart, newStart, oldCount, newCount int
		firstOld, firstNew := true, true
		for i := h.start; i <= h.end; i++ {
			op := ops[i]
			switch op.kind {
			case diffEqual:
				if firstOld {
					oldStart = op.oldN
					firstOld = false
				}
				if firstNew {
					newStart = op.newN
					firstNew = false
				}
				oldCount++
				newCount++
			case diffDelete:
				if firstOld {
					oldStart = op.oldN
					firstOld = false
				}
				if firstNew {
					newStart = op.newN
					firstNew = false
				}
				oldCount++
			case diffInsert:
				if firstOld {
					oldStart = op.oldN
					firstOld = false
				}
				if firstNew {
					newStart = op.newN
					firstNew = false
				}
				newCount++
			}
		}
		if oldCount == 0 && oldStart > 0 {
			oldStart--
		}
		if newCount == 0 && newStart > 0 {
			newStart--
		}
		fmt.Fprintf(&buf, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for i := h.start; i <= h.end; i++ {
			op := ops[i]
			switch op.kind {
			case diffEqual:
				buf.WriteByte(' ')
			case diffDelete:
				buf.WriteByte('-')
			case diffInsert:
				buf.WriteByte('+')
			}
			buf.WriteString(op.line)
			buf.WriteByte('\n')
		}
	}
	return buf.String()
}

func splitLinesNoTrailingEmpty(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return []string{""}
	}
	return strings.Split(s, "\n")
}

func lcsDiff(a, b []string) []diffOp {
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var ops []diffOp
	i, j := 0, 0
	for i < m || j < n {
		switch {
		case i < m && j < n && a[i] == b[j]:
			ops = append(ops, diffOp{kind: diffEqual, line: a[i], oldN: i + 1, newN: j + 1})
			i++
			j++
		case j < n && (i == m || dp[i][j+1] >= dp[i+1][j]):
			ops = append(ops, diffOp{kind: diffInsert, line: b[j], oldN: i + 1, newN: j + 1})
			j++
		default:
			ops = append(ops, diffOp{kind: diffDelete, line: a[i], oldN: i + 1, newN: j + 1})
			i++
		}
	}
	return ops
}
