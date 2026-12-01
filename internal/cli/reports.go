package cli

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/triage"
	"github.com/assay-qa/assay/internal/verifier"
	"github.com/assay-qa/assay/internal/version"
)

type junitTestSuites struct {
	XMLName    xml.Name         `xml:"testsuites"`
	Name       string           `xml:"name,attr"`
	Tests      int              `xml:"tests,attr"`
	Failures   int              `xml:"failures,attr"`
	Errors     int              `xml:"errors,attr"`
	Time       string           `xml:"time,attr"`
	TestSuites []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	Name      string          `xml:"name,attr"`
	Tests     int             `xml:"tests,attr"`
	Failures  int             `xml:"failures,attr"`
	Errors    int             `xml:"errors,attr"`
	Skipped   int             `xml:"skipped,attr"`
	Time      string          `xml:"time,attr"`
	TestCases []junitTestCase `xml:"testcase"`
}

type junitTestCase struct {
	ClassName  string           `xml:"classname,attr"`
	Name       string           `xml:"name,attr"`
	Time       string           `xml:"time,attr"`
	Properties *junitProperties `xml:"properties,omitempty"`
	Failure    *junitMessage    `xml:"failure,omitempty"`
	Error      *junitMessage    `xml:"error,omitempty"`
}

type junitProperties struct {
	Property []junitProperty `xml:"property"`
}

type junitProperty struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type junitMessage struct {
	Type    string `xml:"type,attr,omitempty"`
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

type failingAssertionDetail struct {
	StepID      string
	StepIntent  string
	AssertionID string
	Kind        string
	Expected    string
	Actual      string
	ACClauseID  string
	Error       string
}

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version,omitempty"`
	InformationURI string      `json:"informationUri,omitempty"`
	Rules          []sarifRule `json:"rules,omitempty"`
}

type sarifRule struct {
	ID               string       `json:"id"`
	Name             string       `json:"name,omitempty"`
	ShortDescription sarifMessage `json:"shortDescription"`
}

type sarifResult struct {
	RuleID     string          `json:"ruleId"`
	Level      string          `json:"level"`
	Message    sarifMessage    `json:"message"`
	Locations  []sarifLocation `json:"locations,omitempty"`
	Properties map[string]any  `json:"properties,omitempty"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

// WriteJUnitReport writes a JUnit XML summary linking tests, failing assertions, AC refs, triage outcomes, and quarantine metadata.
func WriteJUnitReport(path string, report RunReport, specsByPath map[string]*spec.TestSpec) error {
	quarantined := quarantinedMap(report.QuarantinedTests)
	cases := make([]junitTestCase, 0, len(report.Results))
	failures := 0
	errorsCount := 0

	for _, res := range report.Results {
		sp := specsByPath[res.SpecFile]
		acRefs := specACRefs(sp)
		tri, hasTri := report.TriageResults[res.TestID]
		isQuarantined := quarantined[res.TestID]

		props := buildJUnitProps(res, acRefs, isQuarantined, tri, hasTri)
		className := filepath.ToSlash(res.SpecFile)
		if className == "" {
			className = "assay"
		}
		tc := junitTestCase{
			ClassName: className,
			Name:      res.TestID,
			Time:      formatSeconds(res.DurationMS),
		}
		if len(props) > 0 {
			tc.Properties = &junitProperties{Property: props}
		}

		if !res.Passed {
			errType := res.ErrorCode
			if errType == "" {
				errType = "ASY-TEST-FAIL"
			}
			msgText := res.Error
			if msgText == "" {
				msgText = fmt.Sprintf("test %s failed (%s)", res.TestID, res.FinalState)
			}
			failing := collectFailingAssertions(res, sp)
			body := formatFailureDetailBody(res, acRefs, isQuarantined, tri, hasTri, failing)
			entry := &junitMessage{
				Type:    errType,
				Message: msgText,
				Body:    body,
			}
			if res.FinalState == runner.StateAborted {
				errorsCount++
				tc.Error = entry
			} else {
				failures++
				tc.Failure = entry
			}
		}
		cases = append(cases, tc)
	}

	suite := junitTestSuite{
		Name:      "assay",
		Tests:     len(report.Results),
		Failures:  failures,
		Errors:    errorsCount,
		Skipped:   0,
		Time:      formatSeconds(report.DurationMS),
		TestCases: cases,
	}
	root := junitTestSuites{
		Name:       "assay",
		Tests:      suite.Tests,
		Failures:   suite.Failures,
		Errors:     suite.Errors,
		Time:       suite.Time,
		TestSuites: []junitTestSuite{suite},
	}

	raw, err := xml.MarshalIndent(root, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JUnit XML: %w", err)
	}
	content := append([]byte(xml.Header), append(raw, '\n')...)
	return writeFileAtomicCLI(path, content, 0o644)
}

// WriteSARIFReport writes a SARIF v2.1.0 JSON report mapping failing assertions and AC references to spec locations.
func WriteSARIFReport(path string, report RunReport, specsByPath map[string]*spec.TestSpec) error {
	quarantined := quarantinedMap(report.QuarantinedTests)
	ruleSet := make(map[string]bool)
	results := make([]sarifResult, 0)

	for _, res := range report.Results {
		if res.Passed {
			continue
		}
		sp := specsByPath[res.SpecFile]
		acRefs := specACRefs(sp)
		tri, hasTri := report.TriageResults[res.TestID]
		isQuarantined := quarantined[res.TestID]

		level := "error"
		if isQuarantined {
			level = "warning"
		}
		uri := filepath.ToSlash(res.SpecFile)
		if uri == "" {
			uri = res.TestID + ".assay.json"
		}

		failing := collectFailingAssertions(res, sp)
		if len(failing) > 0 {
			for _, fa := range failing {
				ruleID := res.ErrorCode
				if ruleID == "" {
					ruleID = "ASY-ASSERT-FAIL"
				}
				ruleSet[ruleID] = true

				msg := fmt.Sprintf("[%s] step %s (%s) assertion %s (%s) failed", res.TestID, fa.StepID, fa.Kind, fa.AssertionID, fa.StepIntent)
				if fa.Expected != "" || fa.Actual != "" {
					msg += fmt.Sprintf(" expected=%q actual=%q", fa.Expected, fa.Actual)
				}
				if fa.Error != "" {
					msg += ": " + fa.Error
				}
				if fa.ACClauseID != "" {
					msg += fmt.Sprintf(" [AC: %s]", fa.ACClauseID)
				} else if len(acRefs) > 0 {
					msg += fmt.Sprintf(" [AC: %s]", strings.Join(acRefs, ", "))
				}

				props := map[string]any{
					"testId":      res.TestID,
					"runId":       res.RunID,
					"stepId":      fa.StepID,
					"assertionId": fa.AssertionID,
					"kind":        fa.Kind,
					"quarantined": isQuarantined,
				}
				if fa.ACClauseID != "" {
					props["acClauseId"] = fa.ACClauseID
				}
				if len(acRefs) > 0 {
					props["acRefs"] = acRefs
				}
				if hasTri {
					props["triageCategory"] = string(tri.Report.Category)
					props["triageConfidence"] = tri.Report.Confidence
				}
				if res.EvidenceManifestPath != "" {
					props["evidenceManifestPath"] = filepath.ToSlash(res.EvidenceManifestPath)
				}

				results = append(results, sarifResult{
					RuleID:  ruleID,
					Level:   level,
					Message: sarifMessage{Text: msg},
					Locations: []sarifLocation{
						{PhysicalLocation: sarifPhysicalLocation{ArtifactLocation: sarifArtifactLocation{URI: uri}}},
					},
					Properties: props,
				})
			}
			continue
		}

		ruleID := res.ErrorCode
		if ruleID == "" {
			ruleID = "ASY-TEST-FAIL"
		}
		ruleSet[ruleID] = true
		msg := fmt.Sprintf("[%s] %s", res.TestID, res.Error)
		if msg == fmt.Sprintf("[%s] ", res.TestID) {
			msg = fmt.Sprintf("[%s] failed in state %s", res.TestID, res.FinalState)
		}
		if len(acRefs) > 0 {
			msg += fmt.Sprintf(" [AC: %s]", strings.Join(acRefs, ", "))
		}
		props := map[string]any{
			"testId":      res.TestID,
			"runId":       res.RunID,
			"finalState":  string(res.FinalState),
			"quarantined": isQuarantined,
		}
		if len(acRefs) > 0 {
			props["acRefs"] = acRefs
		}
		if hasTri {
			props["triageCategory"] = string(tri.Report.Category)
		}
		if res.EvidenceManifestPath != "" {
			props["evidenceManifestPath"] = filepath.ToSlash(res.EvidenceManifestPath)
		}
		results = append(results, sarifResult{
			RuleID:  ruleID,
			Level:   level,
			Message: sarifMessage{Text: msg},
			Locations: []sarifLocation{
				{PhysicalLocation: sarifPhysicalLocation{ArtifactLocation: sarifArtifactLocation{URI: uri}}},
			},
			Properties: props,
		})
	}

	rules := make([]sarifRule, 0, len(ruleSet))
	ruleIDs := make([]string, 0, len(ruleSet))
	for id := range ruleSet {
		ruleIDs = append(ruleIDs, id)
	}
	sort.Strings(ruleIDs)
	for _, id := range ruleIDs {
		rules = append(rules, sarifRule{
			ID:               id,
			Name:             id,
			ShortDescription: sarifMessage{Text: "Assay failure code " + id},
		})
	}

	doc := sarifLog{
		Schema:  "https://json.schemastore.org/sarif-2.1.0.json",
		Version: "2.1.0",
		Runs: []sarifRun{
			{
				Tool: sarifTool{
					Driver: sarifDriver{
						Name:           "Assay",
						Version:        version.Version,
						InformationURI: "https://github.com/assay-qa/assay",
						Rules:          rules,
					},
				},
				Results: results,
			},
		},
	}

	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal SARIF JSON: %w", err)
	}
	raw = append(raw, '\n')
	return writeFileAtomicCLI(path, raw, 0o644)
}

func quarantinedMap(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			out[id] = true
		}
	}
	return out
}

func specACRefs(sp *spec.TestSpec) []string {
	if sp == nil || sp.Metadata == nil {
		return nil
	}
	return sp.Metadata.ACRefs
}

func collectFailingAssertions(res runner.RunResult, sp *spec.TestSpec) []failingAssertionDetail {
	stepByID := make(map[string]spec.Step)
	if sp != nil {
		for _, st := range sp.Steps {
			stepByID[st.ID] = st
		}
	}
	var out []failingAssertionDetail
	for _, stRes := range res.Steps {
		spStep := stepByID[stRes.StepID]
		clauseByID := make(map[string]string, len(spStep.Assertions))
		for _, a := range spStep.Assertions {
			if a.ACClauseID != "" {
				clauseByID[a.ID] = a.ACClauseID
			}
		}
		for _, aRes := range stRes.Assertions {
			if aRes.Verdict == verifier.VerdictFail || aRes.Verdict == verifier.VerdictNeedsReview {
				intent := stRes.Intent
				if intent == "" {
					intent = spStep.Intent
				}
				out = append(out, failingAssertionDetail{
					StepID:      stRes.StepID,
					StepIntent:  intent,
					AssertionID: aRes.AssertionID,
					Kind:        aRes.Kind,
					Expected:    aRes.Expected,
					Actual:      aRes.Actual,
					ACClauseID:  clauseByID[aRes.AssertionID],
					Error:       aRes.Error,
				})
			}
		}
	}
	return out
}

func buildJUnitProps(res runner.RunResult, acRefs []string, isQuarantined bool, tri triage.TriageOutcome, hasTri bool) []junitProperty {
	props := []junitProperty{
		{Name: "runId", Value: res.RunID},
		{Name: "llmCalls", Value: fmt.Sprintf("%d", res.LLMCalls)},
	}
	if res.SpecFile != "" {
		props = append(props, junitProperty{Name: "specFile", Value: filepath.ToSlash(res.SpecFile)})
	}
	for _, ac := range acRefs {
		props = append(props, junitProperty{Name: "acRef", Value: ac})
	}
	if isQuarantined {
		props = append(props, junitProperty{Name: "quarantined", Value: "true"})
	}
	if hasTri {
		props = append(props, junitProperty{Name: "triageCategory", Value: string(tri.Report.Category)})
	}
	return props
}

func formatFailureDetailBody(res runner.RunResult, acRefs []string, isQuarantined bool, tri triage.TriageOutcome, hasTri bool, failing []failingAssertionDetail) string {
	var b strings.Builder
	fmt.Fprintf(&b, "testId=%s runId=%s state=%s code=%s\n", res.TestID, res.RunID, res.FinalState, res.ErrorCode)
	if len(acRefs) > 0 {
		fmt.Fprintf(&b, "acRefs=%s\n", strings.Join(acRefs, ", "))
	}
	if isQuarantined {
		b.WriteString("quarantined=true\n")
	}
	if hasTri {
		fmt.Fprintf(&b, "triage=%s (conf=%.2f): %s\n", tri.Report.Category, tri.Report.Confidence, tri.Report.Summary)
	}
	for _, fa := range failing {
		fmt.Fprintf(&b, "- step=%s assertion=%s kind=%s", fa.StepID, fa.AssertionID, fa.Kind)
		if fa.ACClauseID != "" {
			fmt.Fprintf(&b, " acClauseId=%s", fa.ACClauseID)
		}
		if fa.Expected != "" || fa.Actual != "" {
			fmt.Fprintf(&b, " expected=%q actual=%q", fa.Expected, fa.Actual)
		}
		if fa.Error != "" {
			fmt.Fprintf(&b, " error=%s", fa.Error)
		}
		b.WriteByte('\n')
	}
	if res.EvidenceManifestPath != "" {
		fmt.Fprintf(&b, "evidenceManifest=%s\n", filepath.ToSlash(res.EvidenceManifestPath))
	}
	return b.String()
}

func formatSeconds(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	return fmt.Sprintf("%.3f", float64(ms)/1000.0)
}
