package model

import (
	"encoding/json"
	"fmt"
	"strings"
)

var (
	validVerdicts = map[string]bool{
		"PASS":         true,
		"FAIL":         true,
		"INCONCLUSIVE": true,
	}
	validTriageCategories = map[string]bool{
		"PRODUCT_BUG": true,
		"UI_DRIFT":    true,
		"FLAKE":       true,
		"ENV_DATA":    true,
		"MODEL_ERROR": true,
	}
	validPatchTypes = map[string]bool{
		"LOCATOR_UPDATE":     true,
		"STEP_SPLIT":         true,
		"EXPECTATION_CHANGE": true,
	}
	validPatchOps = map[string]bool{
		"replace": true,
		"add":     true,
		"remove":  true,
	}
	validCoverageStates = map[string]bool{
		"COVERED":   true,
		"PARTIAL":   true,
		"UNCOVERED": true,
	}
)

// ValidateRoleOutput enforces strict JSON output contracts from schemas/roles.v1.json
// and validates citedEvidenceIds grounding when validEvidenceIDs is provided.
func ValidateRoleOutput(role RoleID, rawJSON []byte, validEvidenceIDs map[string]bool) (map[string]any, error) {
	var data map[string]any
	if err := json.Unmarshal(rawJSON, &data); err != nil || data == nil {
		return nil, &SchemaError{RoleID: role, Message: "response must be a valid JSON object"}
	}

	switch role {
	case RolePlanner:
		if err := validateRole01(data); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	case RoleActor:
		if err := validateRole02(data); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	case RoleVisualVerifier:
		if err := validateRole03(data); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	case RoleAssertionJudge:
		if err := validateRole04(data, validEvidenceIDs); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	case RoleFailureTriager:
		if err := validateRole05(data, validEvidenceIDs); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	case RoleSelfHealer:
		if err := validateRole06(data); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	case RoleCoverageMapper:
		if err := validateRole07(data); err != nil {
			return nil, &SchemaError{RoleID: role, Message: err.Error()}
		}
	default:
		return nil, &SchemaError{RoleID: role, Message: fmt.Sprintf("unsupported roleId %q", role)}
	}
	return data, nil
}

func validateRole01(data map[string]any) error {
	outlines, ok := data["outlines"].([]any)
	if !ok {
		return fmt.Errorf("outlines must be an array")
	}
	for i, raw := range outlines {
		obj, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("outlines[%d] must be an object", i)
		}
		if !isNonEmptyString(obj["title"]) {
			return fmt.Errorf("outlines[%d].title must be a non-empty string", i)
		}
		if _, ok := obj["acRefs"].([]any); !ok {
			return fmt.Errorf("outlines[%d].acRefs must be an array", i)
		}
		steps, ok := obj["steps"].([]any)
		if !ok {
			return fmt.Errorf("outlines[%d].steps must be an array", i)
		}
		for j, rawStep := range steps {
			st, ok := rawStep.(map[string]any)
			if !ok {
				return fmt.Errorf("outlines[%d].steps[%d] must be an object", i, j)
			}
			if !isNonEmptyString(st["intent"]) {
				return fmt.Errorf("outlines[%d].steps[%d].intent must be non-empty", i, j)
			}
			if !isNonEmptyString(st["action"]) {
				return fmt.Errorf("outlines[%d].steps[%d].action must be non-empty", i, j)
			}
		}
	}
	return nil
}

func validateRole02(data map[string]any) error {
	if !isNonEmptyString(data["command"]) {
		return fmt.Errorf("command must be a non-empty string")
	}
	if _, ok := data["primaryLocator"].(map[string]any); !ok {
		return fmt.Errorf("primaryLocator must be an object")
	}
	if _, ok := data["fallbackLocators"].([]any); !ok {
		return fmt.Errorf("fallbackLocators must be an array")
	}
	if err := checkConfidence(data["confidence"]); err != nil {
		return err
	}
	if _, ok := data["requiresHeaded"].(bool); !ok {
		return fmt.Errorf("requiresHeaded must be a boolean")
	}
	return nil
}

func validateRole03(data map[string]any) error {
	verdict, _ := data["verdict"].(string)
	if !validVerdicts[verdict] {
		return fmt.Errorf("invalid verdict %q", verdict)
	}
	if err := checkConfidence(data["confidence"]); err != nil {
		return err
	}
	boxes, ok := data["regionBoxes"].([]any)
	if !ok {
		return fmt.Errorf("regionBoxes must be an array")
	}
	for i, raw := range boxes {
		box, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("regionBoxes[%d] must be an object", i)
		}
		for _, k := range []string{"x", "y", "w", "h"} {
			if _, ok := box[k].(float64); !ok {
				return fmt.Errorf("regionBoxes[%d].%s must be numeric", i, k)
			}
		}
	}
	if _, ok := data["citedDiffMetrics"].([]any); !ok {
		return fmt.Errorf("citedDiffMetrics must be an array")
	}
	if !isNonEmptyString(data["reasoning"]) {
		return fmt.Errorf("reasoning must be a non-empty string")
	}
	return nil
}

func validateRole04(data map[string]any, validEvidenceIDs map[string]bool) error {
	verdict, _ := data["verdict"].(string)
	if !validVerdicts[verdict] {
		return fmt.Errorf("invalid verdict %q", verdict)
	}
	if err := checkConfidence(data["confidence"]); err != nil {
		return err
	}
	if err := checkCitedEvidenceIDs(data["citedEvidenceIds"], validEvidenceIDs); err != nil {
		return err
	}
	if !isNonEmptyString(data["reasoning"]) {
		return fmt.Errorf("reasoning must be a non-empty string")
	}
	return nil
}

func validateRole05(data map[string]any, validEvidenceIDs map[string]bool) error {
	cat, _ := data["category"].(string)
	if !validTriageCategories[cat] {
		return fmt.Errorf("invalid category %q", cat)
	}
	if err := checkConfidence(data["confidence"]); err != nil {
		return err
	}
	if !isNonEmptyString(data["summary"]) {
		return fmt.Errorf("summary must be a non-empty string")
	}
	if err := checkCitedEvidenceIDs(data["citedEvidenceIds"], validEvidenceIDs); err != nil {
		return err
	}
	if _, ok := data["isExpectationBroken"].(bool); !ok {
		return fmt.Errorf("isExpectationBroken must be a boolean")
	}
	if !isNonEmptyString(data["recommendedNextAction"]) {
		return fmt.Errorf("recommendedNextAction must be a non-empty string")
	}
	return nil
}

func validateRole06(data map[string]any) error {
	pt, _ := data["patchType"].(string)
	if !validPatchTypes[pt] {
		return fmt.Errorf("invalid patchType %q", pt)
	}
	if _, ok := data["requiresLeadApproval"].(bool); !ok {
		return fmt.Errorf("requiresLeadApproval must be a boolean")
	}
	if !isNonEmptyString(data["stepId"]) {
		return fmt.Errorf("stepId must be a non-empty string")
	}
	ops, ok := data["jsonPatchOps"].([]any)
	if !ok || len(ops) == 0 {
		return fmt.Errorf("jsonPatchOps must be a non-empty array")
	}
	for i, rawOp := range ops {
		opObj, ok := rawOp.(map[string]any)
		if !ok {
			return fmt.Errorf("jsonPatchOps[%d] must be an object", i)
		}
		op, _ := opObj["op"].(string)
		if !validPatchOps[op] {
			return fmt.Errorf("jsonPatchOps[%d].op invalid: %q", i, op)
		}
		path, _ := opObj["path"].(string)
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("jsonPatchOps[%d].path must start with '/'", i)
		}
		if (op == "replace" || op == "add") && !hasKey(opObj, "value") {
			return fmt.Errorf("jsonPatchOps[%d] with op=%q requires 'value'", i, op)
		}
	}
	if !isNonEmptyString(data["rationale"]) {
		return fmt.Errorf("rationale must be a non-empty string")
	}
	if !isNonEmptyString(data["citedRef"]) {
		return fmt.Errorf("citedRef must be a non-empty string")
	}
	return nil
}

func validateRole07(data map[string]any) error {
	mappings, ok := data["mappings"].([]any)
	if !ok {
		return fmt.Errorf("mappings must be an array")
	}
	for i, raw := range mappings {
		m, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("mappings[%d] must be an object", i)
		}
		if !isNonEmptyString(m["acId"]) {
			return fmt.Errorf("mappings[%d].acId must be a non-empty string", i)
		}
		state, _ := m["coverageState"].(string)
		if !validCoverageStates[state] {
			return fmt.Errorf("mappings[%d].coverageState invalid: %q", i, state)
		}
		if _, ok := m["matchedTestIds"].([]any); !ok {
			return fmt.Errorf("mappings[%d].matchedTestIds must be an array", i)
		}
		if _, ok := m["missingClauses"].([]any); !ok {
			return fmt.Errorf("mappings[%d].missingClauses must be an array", i)
		}
	}
	return nil
}

func checkConfidence(v any) error {
	c, ok := v.(float64)
	if !ok || c < 0.0 || c > 1.0 {
		return fmt.Errorf("confidence must be a number in [0, 1]")
	}
	return nil
}

func checkCitedEvidenceIDs(v any, validIDs map[string]bool) error {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return fmt.Errorf("citedEvidenceIds must be a non-empty list of strings")
	}
	for i, item := range arr {
		id, ok := item.(string)
		if !ok || strings.TrimSpace(id) == "" {
			return fmt.Errorf("citedEvidenceIds[%d] must be a non-empty string", i)
		}
		if len(validIDs) > 0 && !validIDs[id] {
			return fmt.Errorf("citedEvidenceIds contains ungrounded ID %q", id)
		}
	}
	return nil
}

func isNonEmptyString(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

// RoleSchema returns a compact JSON Schema for the given role to pass to structured-output providers.
func RoleSchema(role RoleID) json.RawMessage {
	switch role {
	case RolePlanner:
		return json.RawMessage(`{"type":"object","required":["outlines"],"properties":{"outlines":{"type":"array","items":{"type":"object","required":["title","acRefs","steps"],"properties":{"title":{"type":"string"},"acRefs":{"type":"array","items":{"type":"string"}},"steps":{"type":"array","items":{"type":"object","required":["intent","action"],"properties":{"intent":{"type":"string"},"action":{"type":"string"},"targetHint":{"type":"string"},"inputValue":{"type":"string"}}}}}}}}}`)
	case RoleActor:
		return json.RawMessage(`{"type":"object","required":["command","primaryLocator","fallbackLocators","confidence","requiresHeaded"],"properties":{"command":{"type":"string"},"primaryLocator":{"type":"object"},"fallbackLocators":{"type":"array","items":{"type":"object"}},"confidence":{"type":"number"},"requiresHeaded":{"type":"boolean"}}}`)
	case RoleVisualVerifier:
		return json.RawMessage(`{"type":"object","required":["verdict","confidence","regionBoxes","citedDiffMetrics","reasoning"],"properties":{"verdict":{"type":"string","enum":["PASS","FAIL","INCONCLUSIVE"]},"confidence":{"type":"number"},"regionBoxes":{"type":"array","items":{"type":"object","required":["x","y","w","h"],"properties":{"x":{"type":"number"},"y":{"type":"number"},"w":{"type":"number"},"h":{"type":"number"}}}},"citedDiffMetrics":{"type":"array","items":{"type":"string"}},"reasoning":{"type":"string"}}}`)
	case RoleAssertionJudge:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["verdict","confidence","citedEvidenceIds","reasoning"],"properties":{"verdict":{"type":"string","enum":["PASS","FAIL","INCONCLUSIVE"]},"confidence":{"type":"number"},"citedEvidenceIds":{"type":"array","items":{"type":"string"}},"reasoning":{"type":"string"}}}`)
	case RoleFailureTriager:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["category","confidence","summary","citedEvidenceIds","isExpectationBroken","recommendedNextAction"],"properties":{"category":{"type":"string","enum":["PRODUCT_BUG","UI_DRIFT","FLAKE","ENV_DATA","MODEL_ERROR"]},"confidence":{"type":"number"},"summary":{"type":"string"},"citedEvidenceIds":{"type":"array","items":{"type":"string"}},"isExpectationBroken":{"type":"boolean"},"recommendedNextAction":{"type":"string"}}}`)
	case RoleSelfHealer:
		return json.RawMessage(`{"type":"object","additionalProperties":false,"required":["patchType","requiresLeadApproval","stepId","jsonPatchOps","rationale","citedRef"],"properties":{"patchType":{"type":"string","enum":["LOCATOR_UPDATE","STEP_SPLIT","EXPECTATION_CHANGE"]},"requiresLeadApproval":{"type":"boolean"},"stepId":{"type":"string"},"jsonPatchOps":{"type":"array","items":{"type":"object","required":["op","path"],"properties":{"op":{"type":"string","enum":["replace","add","remove"]},"path":{"type":"string"},"value":{}}}},"rationale":{"type":"string"},"citedRef":{"type":"string"}}}`)
	case RoleCoverageMapper:
		return json.RawMessage(`{"type":"object","required":["mappings"],"properties":{"mappings":{"type":"array","items":{"type":"object","required":["acId","coverageState","matchedTestIds","missingClauses"],"properties":{"acId":{"type":"string"},"coverageState":{"type":"string","enum":["COVERED","PARTIAL","UNCOVERED"]},"matchedTestIds":{"type":"array","items":{"type":"string"}},"missingClauses":{"type":"array","items":{"type":"string"}}}}}}}`)
	default:
		return json.RawMessage(`{"type":"object"}`)
	}
}
