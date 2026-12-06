package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/assay-qa/assay/internal/coverage"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
)

// PRSummaryCommentMarker identifies Assay's sticky PR comment for idempotent updates.
const PRSummaryCommentMarker = "<!-- assay-pr-summary -->"

// PRSummaryOptions configures optional context rendered into the PR Markdown summary.
type PRSummaryOptions struct {
	BaseURL              string
	Env                  string
	EvidenceArtifactName string
	Coverage             *coverage.Matrix
}

// WritePRSummary renders a deterministic GitHub-flavored Markdown summary and writes it atomically.
func WritePRSummary(path string, report RunReport, specsByPath map[string]*spec.TestSpec, opts PRSummaryOptions) error {
	md := RenderPRSummaryMarkdown(report, specsByPath, opts)
	return writeFileAtomicCLI(path, []byte(md), 0o644)
}

// RenderPRSummaryMarkdown formats an Assay run report into structured Markdown for PR comments and CI job summaries.
func RenderPRSummaryMarkdown(report RunReport, specsByPath map[string]*spec.TestSpec, opts PRSummaryOptions) string {
	var b strings.Builder

	status := overallSummaryStatus(report)
	quarantined := quarantinedMap(report.QuarantinedTests)

	b.WriteString(PRSummaryCommentMarker)
	b.WriteString("\n")
	fmt.Fprintf(&b, "## Assay QA Summary — %s\n\n", status)

	b.WriteString("| Passed | Failed | Quarantined | Needs Review | Aborted | AC Coverage | LLM Cost |\n")
	b.WriteString("| :---: | :---: | :---: | :---: | :---: | :---: | :---: |\n")
	fmt.Fprintf(
		&b,
		"| %s | %d | %s | %d | %d | %s | $%.4f (%d calls) |\n\n",
		formatPassedCell(report),
		report.FailedSpecs,
		formatQuarantinedCell(report),
		report.NeedsReviewSpecs,
		report.AbortedSpecs,
		formatACCoverageCell(report, opts.Coverage),
		report.TotalCostUSD,
		report.TotalLLMCalls,
	)

	var failedResults []runner.RunResult
	for _, res := range report.Results {
		if !res.Passed {
			failedResults = append(failedResults, res)
		}
	}

	if len(failedResults) > 0 {
		b.WriteString("### Failures & Findings\n\n")
		b.WriteString("| Test | Status | Failing Step | ROLE-05 Triage | Local Repro |\n")
		b.WriteString("| --- | --- | --- | --- | --- |\n")
		for _, res := range failedResults {
			sp := specsByPath[res.SpecFile]
			isQuarantined := quarantined[res.TestID]

			testLabel := fmt.Sprintf("`%s`", sanitizeMarkdownCode(res.TestID))
			if isQuarantined {
				testLabel += " (quarantined)"
			}
			rowStatus := resultStatusLabel(res, isQuarantined)
			failStep := sanitizeTableCell(describeFailingStep(res, sp))
			triageCell := formatTriageBadgeCell(report, res.TestID)
			reproCmd := formatLocalReproCommand(res, opts.BaseURL)
			reproCell := fmt.Sprintf("`%s`", sanitizeMarkdownCode(reproCmd))

			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
				sanitizeTableCell(testLabel),
				rowStatus,
				failStep,
				triageCell,
				reproCell,
			)
		}
		b.WriteString("\n")
	} else {
		b.WriteString("### Local Repro\n\n")
		b.WriteString("```bash\n")
		b.WriteString(formatSuiteReproCommand(report.Results, opts.BaseURL))
		b.WriteString("\n```\n\n")
	}

	if report.FlakyPassedSpecs > 0 {
		b.WriteString("### Flaky Passes\n\n")
		for _, res := range report.Results {
			if res.Passed && res.FlakyPass {
				fmt.Fprintf(&b, "- `%s`: `FLAKY_PASS` (recovered after %d retry(s))\n", sanitizeMarkdownCode(res.TestID), res.TestRetriesUsed)
			}
		}
		b.WriteString("\n")
	}

	if previewRows := collectEvidencePreviewRows(report); len(previewRows) > 0 {
		b.WriteString("### Contact-Sheet & Evidence Preview\n\n")
		b.WriteString("| Test | Contact Sheet / Failure Capture | Video | Redaction | Evidence Artifact |\n")
		b.WriteString("| --- | --- | --- | --- | --- |\n")
		artifactCell := "—"
		if art := strings.TrimSpace(opts.EvidenceArtifactName); art != "" {
			artifactCell = fmt.Sprintf("`%s`", sanitizeMarkdownCode(art))
		}
		for _, row := range previewRows {
			fmt.Fprintf(
				&b,
				"| `%s` | %s | %s | %s | %s |\n",
				sanitizeMarkdownCode(row.testID),
				row.previewCell,
				row.videoCell,
				row.redactionCell,
				artifactCell,
			)
		}
		b.WriteString("\n")
	}

	if len(report.Warnings) > 0 {
		b.WriteString("### Warnings\n\n")
		for _, w := range report.Warnings {
			fmt.Fprintf(&b, "- %s\n", strings.TrimSpace(w))
		}
		b.WriteString("\n")
	}

	var metaParts []string
	metaParts = append(metaParts, fmt.Sprintf("Total Specs: %d", report.TotalSpecs))
	metaParts = append(metaParts, fmt.Sprintf("Duration: %.2fs", float64(report.DurationMS)/1000.0))
	if envName := strings.TrimSpace(opts.Env); envName != "" {
		metaParts = append(metaParts, fmt.Sprintf("Env: `%s`", sanitizeMarkdownCode(envName)))
	}
	if art := strings.TrimSpace(opts.EvidenceArtifactName); art != "" {
		metaParts = append(metaParts, fmt.Sprintf("Evidence Artifact: `%s`", sanitizeMarkdownCode(art)))
	}
	b.WriteString("_")
	b.WriteString(strings.Join(metaParts, " · "))
	b.WriteString("_\n")

	return b.String()
}

func overallSummaryStatus(report RunReport) string {
	if report.AbortedSpecs > 0 {
		return "FAILED"
	}
	if report.FailedSpecs > 0 {
		if report.FailedSpecs == report.QuarantinedFailedSpecs {
			return "QUARANTINED"
		}
		return "FAILED"
	}
	if report.NeedsReviewSpecs > 0 {
		return "NEEDS_REVIEW"
	}
	if report.FlakyPassedSpecs > 0 {
		return "FLAKY_PASS"
	}
	return "PASSED"
}

func formatPassedCell(report RunReport) string {
	if report.FlakyPassedSpecs > 0 {
		return fmt.Sprintf("%d (%d flaky)", report.PassedSpecs, report.FlakyPassedSpecs)
	}
	return fmt.Sprintf("%d", report.PassedSpecs)
}

func formatQuarantinedCell(report RunReport) string {
	totalQuarantined := len(report.QuarantinedTests)
	if report.QuarantinedFailedSpecs > 0 {
		if totalQuarantined > report.QuarantinedFailedSpecs {
			return fmt.Sprintf("%d (%d failed)", totalQuarantined, report.QuarantinedFailedSpecs)
		}
		return fmt.Sprintf("%d (failed)", report.QuarantinedFailedSpecs)
	}
	return fmt.Sprintf("%d", totalQuarantined)
}

func formatACCoverageCell(report RunReport, cov *coverage.Matrix) string {
	if cov != nil && cov.Summary.TotalACs > 0 {
		return fmt.Sprintf("%.1f%% (%d/%d)", cov.Summary.CoveragePct, cov.Summary.CoveredPassing, cov.Summary.TotalACs)
	}
	if report.ACCoveragePct != nil {
		if report.ACTotalCount > 0 {
			return fmt.Sprintf("%.1f%% (%d/%d)", *report.ACCoveragePct, report.ACCoveredCount, report.ACTotalCount)
		}
		return fmt.Sprintf("%.1f%%", *report.ACCoveragePct)
	}
	return "N/A"
}

func resultStatusLabel(res runner.RunResult, isQuarantined bool) string {
	if isQuarantined {
		return "QUARANTINED"
	}
	switch res.FinalState {
	case runner.StateAborted:
		return "ABORTED"
	case runner.StateNeedsReview:
		return "NEEDS_REVIEW"
	default:
		return "FAILED"
	}
}

func describeFailingStep(res runner.RunResult, sp *spec.TestSpec) string {
	stepIntentByID := make(map[string]string)
	if sp != nil {
		for _, st := range sp.Steps {
			stepIntentByID[st.ID] = st.Intent
		}
	}

	var failedStep *runner.StepResult
	for i := range res.Steps {
		if !res.Steps[i].Passed {
			failedStep = &res.Steps[i]
			break
		}
	}

	if failedStep != nil {
		intent := strings.TrimSpace(failedStep.Intent)
		if intent == "" {
			intent = strings.TrimSpace(stepIntentByID[failedStep.StepID])
		}
		errCode := strings.TrimSpace(failedStep.ErrorCode)
		if errCode == "" {
			errCode = strings.TrimSpace(res.ErrorCode)
		}

		label := fmt.Sprintf("`%s`", sanitizeMarkdownCode(failedStep.StepID))
		if intent != "" {
			label += ": " + intent
		}
		if errCode != "" {
			label += fmt.Sprintf(" (`%s`)", sanitizeMarkdownCode(errCode))
		}
		failing := collectFailingAssertions(res, sp)
		for _, fa := range failing {
			if fa.StepID == failedStep.StepID && fa.Error != "" {
				label += " — " + truncateSingleLine(fa.Error, 90)
				break
			}
		}
		if len(failing) == 0 && failedStep.Error != "" {
			label += " — " + truncateSingleLine(failedStep.Error, 90)
		} else if len(failing) == 0 && res.Error != "" {
			label += " — " + truncateSingleLine(res.Error, 90)
		}
		return label
	}

	if res.ErrorCode != "" && res.Error != "" {
		return fmt.Sprintf("`%s`: %s", sanitizeMarkdownCode(res.ErrorCode), truncateSingleLine(res.Error, 100))
	}
	if res.Error != "" {
		return truncateSingleLine(res.Error, 100)
	}
	if res.ErrorCode != "" {
		return fmt.Sprintf("`%s`", sanitizeMarkdownCode(res.ErrorCode))
	}
	return "—"
}

func formatTriageBadgeCell(report RunReport, testID string) string {
	tri, ok := report.TriageResults[testID]
	if !ok {
		return "—"
	}
	cat := strings.TrimSpace(string(tri.Report.Category))
	if cat == "" {
		cat = "UNKNOWN"
	}
	badge := fmt.Sprintf("`[%s]` (%.0f%%)", sanitizeMarkdownCode(cat), tri.Report.Confidence*100)
	summary := strings.TrimSpace(tri.Report.Summary)
	if summary != "" {
		return sanitizeTableCell(badge + " " + truncateSingleLine(summary, 90))
	}
	return badge
}

func formatLocalReproCommand(res runner.RunResult, baseURL string) string {
	specTarget := filepath.ToSlash(strings.TrimSpace(res.SpecFile))
	if specTarget == "" {
		specTarget = strings.TrimSpace(res.TestID) + ".assay.json"
	}
	args := []string{"assay", "run", shellQuoteIfNeeded(specTarget)}
	if trimmedURL := strings.TrimSpace(baseURL); trimmedURL != "" {
		args = append(args, "--base-url", shellQuoteIfNeeded(trimmedURL))
	}
	for _, st := range res.Steps {
		if !st.Passed && strings.TrimSpace(st.StepID) != "" {
			args = append(args, "--step", shellQuoteIfNeeded(strings.TrimSpace(st.StepID)))
			break
		}
	}
	return strings.Join(args, " ")
}

func formatSuiteReproCommand(results []runner.RunResult, baseURL string) string {
	if len(results) == 0 {
		if trimmedURL := strings.TrimSpace(baseURL); trimmedURL != "" {
			return fmt.Sprintf("assay run tests/**/*.assay.json --base-url %s", shellQuoteIfNeeded(trimmedURL))
		}
		return "assay run tests/**/*.assay.json"
	}
	targets := make([]string, 0, len(results))
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		target := filepath.ToSlash(strings.TrimSpace(r.SpecFile))
		if target == "" {
			target = strings.TrimSpace(r.TestID) + ".assay.json"
		}
		if !seen[target] {
			seen[target] = true
			targets = append(targets, shellQuoteIfNeeded(target))
		}
	}
	cmd := "assay run " + strings.Join(targets, " ")
	if trimmedURL := strings.TrimSpace(baseURL); trimmedURL != "" {
		cmd += " --base-url " + shellQuoteIfNeeded(trimmedURL)
	}
	return cmd
}

func shellQuoteIfNeeded(s string) string {
	if s == "" {
		return `""`
	}
	if strings.ContainsAny(s, " \t\n'\"\\$`") {
		return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
	}
	return s
}

func sanitizeTableCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.TrimSpace(s)
}

func sanitizeMarkdownCode(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "`", "'")
	return strings.TrimSpace(s)
}

func truncateSingleLine(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxLen <= 3 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

type evidencePreviewRow struct {
	testID        string
	previewCell   string
	videoCell     string
	redactionCell string
}

func loadManifestForPreview(manifestPath string) *evidence.Manifest {
	trimmed := strings.TrimSpace(manifestPath)
	if trimmed == "" {
		return nil
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		return nil
	}
	var m evidence.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return &m
}

func collectEvidencePreviewRows(report RunReport) []evidencePreviewRow {
	var rows []evidencePreviewRow
	for _, res := range report.Results {
		m := loadManifestForPreview(res.EvidenceManifestPath)
		if m == nil {
			continue
		}
		var screenshotPath string
		for i := len(m.StepOffsets) - 1; i >= 0; i-- {
			if strings.TrimSpace(m.StepOffsets[i].ScreenshotPath) != "" {
				screenshotPath = strings.TrimSpace(m.StepOffsets[i].ScreenshotPath)
				break
			}
		}
		csPath := strings.TrimSpace(m.ContactSheetPath)
		vidPath := strings.TrimSpace(m.VideoPath)
		if csPath == "" && screenshotPath == "" && vidPath == "" {
			continue
		}

		previewParts := make([]string, 0, 2)
		if csPath != "" {
			previewParts = append(previewParts, fmt.Sprintf("`%s`", sanitizeMarkdownCode(csPath)))
		}
		if screenshotPath != "" {
			previewParts = append(previewParts, fmt.Sprintf("`%s`", sanitizeMarkdownCode(screenshotPath)))
		}
		previewCell := "—"
		if len(previewParts) > 0 {
			previewCell = strings.Join(previewParts, ", ")
		}

		videoCell := "—"
		if vidPath != "" {
			videoCell = fmt.Sprintf("`%s`", sanitizeMarkdownCode(vidPath))
		}

		redactionCell := fmt.Sprintf(
			"%d headers, %d masks",
			m.RedactionSummary.HARHeadersScrubbedCount,
			m.RedactionSummary.ScreenshotBoxesMaskedCount,
		)
		rows = append(rows, evidencePreviewRow{
			testID:        res.TestID,
			previewCell:   previewCell,
			videoCell:     videoCell,
			redactionCell: redactionCell,
		})
	}
	return rows
}
