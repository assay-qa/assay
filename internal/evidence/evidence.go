// Package evidence defines scrubbed Evidence Bundle schemas and redaction contracts (TSD-MOD-07, ADR-006).
package evidence

import "context"

// RedactionSummary records deterministic header scrubbing and screenshot masking audit counts.
type RedactionSummary struct {
	HARHeadersScrubbedCount    int  `json:"harHeadersScrubbedCount"`
	ScreenshotBoxesMaskedCount int  `json:"screenshotBoxesMaskedCount"`
	RedactionVerified          bool `json:"redactionVerified"`
}

// StepOffset maps a test step to video timeline offsets and failure capture files.
type StepOffset struct {
	StepID           string   `json:"stepId"`
	VideoOffsetMS    float64  `json:"videoOffsetMs"`
	SnapshotDiffPath string   `json:"snapshotDiffPath,omitempty"`
	ScreenshotPath   string   `json:"screenshotPath,omitempty"`
	ConsoleErrorIDs  []string `json:"consoleErrorIds,omitempty"`
	HAREntryIndices  []int    `json:"harEntryIndices,omitempty"`
}

// Manifest mirrors schemas/evidence.manifest.v1.json.
type Manifest struct {
	SchemaVersion    string           `json:"schemaVersion"`
	RunID            string           `json:"runId"`
	TestID           string           `json:"testId"`
	BuildSHA         string           `json:"buildSha,omitempty"`
	VideoPath        string           `json:"videoPath,omitempty"`
	ContactSheetPath string           `json:"contactSheetPath,omitempty"`
	ScrubbedHARPath  string           `json:"scrubbedHarPath,omitempty"`
	ConsolePath      string           `json:"consolePath,omitempty"`
	PageErrorsPath   string           `json:"pageErrorsPath,omitempty"`
	DesktopTracePath string           `json:"desktopTracePath,omitempty"`
	RedactionSummary RedactionSummary `json:"redactionSummary"`
	StepOffsets      []StepOffset     `json:"stepOffsets"`
}

// SecretBox identifies sensitive screen coordinates to mask before persisting screenshots.
type SecretBox struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Scrubber strips sensitive credentials from HAR logs and masks secret screenshot regions.
type Scrubber interface {
	ScrubHAR(ctx context.Context, inPath, outPath string) (int, error)
	MaskScreenshot(ctx context.Context, inPath, outPath string, boxes []SecretBox) (int, error)
}
