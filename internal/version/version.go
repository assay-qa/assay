// Package version exposes build-time version metadata for the assay binary.
package version

import "fmt"

var (
	// Version is the semantic version injected via -ldflags in releases.
	Version = "0.1.0-dev"
	// Commit is the Git revision injected at build time.
	Commit = "none"
	// Date is the build timestamp in RFC3339 format.
	Date = "unknown"
)

// Info describes build metadata in a JSON-serializable structure.
type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

// Current returns the structured build metadata.
func Current() Info {
	return Info{
		Version: Version,
		Commit:  Commit,
		Date:    Date,
	}
}

// String formats build metadata for human-readable CLI output.
func String() string {
	return fmt.Sprintf("assay %s (commit %s, built %s)", Version, Commit, Date)
}
