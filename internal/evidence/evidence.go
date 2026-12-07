// Package evidence defines scrubbed Evidence Bundle schemas and redaction contracts (TSD-MOD-07, ADR-006).
package evidence

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// SchemaVersionV1 matches schemas/evidence.manifest.v1.json.
	SchemaVersionV1 = "evidence.manifest.v1"
	// RedactedPlaceholder replaces sensitive credential values in scrubbed artifacts.
	RedactedPlaceholder = "<redacted>"
	// ErrCodeRedaction is returned when evidence scrubbing or screenshot masking fails closed.
	ErrCodeRedaction = "ASY-SEC-REDACT"
	// ErrCodeNoFFmpeg signals degraded capture when ffmpeg is unavailable.
	ErrCodeNoFFmpeg = "ASY-EVID-NOFFMPEG"
)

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

// DesktopVideoSummary records ADR-010 external desktop video metadata and trace alignment counts.
type DesktopVideoSummary struct {
	Available           bool    `json:"available"`
	Warning             string  `json:"warning,omitempty"`
	Codec               string  `json:"codec,omitempty"`
	Framerate           int     `json:"framerate,omitempty"`
	MaskedBoxesCount    int     `json:"maskedBoxesCount,omitempty"`
	SpawnEpochMS        float64 `json:"spawnEpochMs,omitempty"`
	PTS0EpochMS         float64 `json:"pts0EpochMs,omitempty"`
	StopEpochMS         float64 `json:"stopEpochMs,omitempty"`
	DurationMS          float64 `json:"durationMs,omitempty"`
	AlignedEventsCount  int     `json:"alignedEventsCount,omitempty"`
	InBoundsEventsCount int     `json:"inBoundsEventsCount,omitempty"`
}

// Manifest mirrors schemas/evidence.manifest.v1.json.
type Manifest struct {
	SchemaVersion    string               `json:"schemaVersion"`
	RunID            string               `json:"runId"`
	TestID           string               `json:"testId"`
	BuildSHA         string               `json:"buildSha,omitempty"`
	VideoPath        string               `json:"videoPath,omitempty"`
	ContactSheetPath string               `json:"contactSheetPath,omitempty"`
	ScrubbedHARPath  string               `json:"scrubbedHarPath,omitempty"`
	ConsolePath      string               `json:"consolePath,omitempty"`
	PageErrorsPath   string               `json:"pageErrorsPath,omitempty"`
	DesktopTracePath string               `json:"desktopTracePath,omitempty"`
	DesktopVideo     *DesktopVideoSummary `json:"desktopVideo,omitempty"`
	RedactionSummary RedactionSummary     `json:"redactionSummary"`
	StepOffsets      []StepOffset         `json:"stepOffsets"`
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

// ValidateManifest checks required fields and invariants from schemas/evidence.manifest.v1.json.
func ValidateManifest(m *Manifest) error {
	if m == nil {
		return fmt.Errorf("manifest cannot be nil")
	}
	if m.SchemaVersion != SchemaVersionV1 {
		return fmt.Errorf("invalid schemaVersion %q (expected %q)", m.SchemaVersion, SchemaVersionV1)
	}
	if strings.TrimSpace(m.RunID) == "" {
		return fmt.Errorf("runId must be non-empty")
	}
	if strings.TrimSpace(m.TestID) == "" {
		return fmt.Errorf("testId must be non-empty")
	}
	if m.RedactionSummary.HARHeadersScrubbedCount < 0 || m.RedactionSummary.ScreenshotBoxesMaskedCount < 0 {
		return fmt.Errorf("redactionSummary counts must be >= 0")
	}
	if m.DesktopVideo != nil {
		if m.DesktopVideo.Framerate < 0 || m.DesktopVideo.DurationMS < 0 ||
			m.DesktopVideo.AlignedEventsCount < 0 || m.DesktopVideo.InBoundsEventsCount < 0 {
			return fmt.Errorf("desktopVideo counts and durations must be >= 0")
		}
	}
	if m.StepOffsets == nil {
		return fmt.Errorf("stepOffsets must be a non-nil array")
	}
	for i, so := range m.StepOffsets {
		if strings.TrimSpace(so.StepID) == "" {
			return fmt.Errorf("stepOffsets[%d].stepId must be non-empty", i)
		}
		if so.VideoOffsetMS < 0 {
			return fmt.Errorf("stepOffsets[%d].videoOffsetMs must be >= 0", i)
		}
	}
	return nil
}

// SaveManifest validates and atomically writes m to path.
func SaveManifest(path string, m *Manifest) error {
	if m != nil && m.StepOffsets == nil {
		m.StepOffsets = []StepOffset{}
	}
	if err := ValidateManifest(m); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o600)
}

// LoadManifest reads, decodes, and validates an evidence.manifest.v1 file from disk.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode manifest %s: %w", path, err)
	}
	if err := ValidateManifest(&m); err != nil {
		return nil, fmt.Errorf("validate manifest %s: %w", path, err)
	}
	return &m, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
