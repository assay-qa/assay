package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/assay-qa/assay/internal/evidence"
)

// GCReport summarizes local evidence retention cleanup.
type GCReport struct {
	EvidenceDir string `json:"evidenceDir"`
	Keep        int    `json:"keep"`
	Removed     int    `json:"removed"`
}

func runGC(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	evidenceDir := fs.String("evidence-dir", filepath.Join(".assay", "evidence"), "Evidence bundle directory to prune")
	keep := fs.Int("keep", 50, "Number of newest run directories to retain")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if *keep <= 0 {
		fmt.Fprintln(stderr, "keep must be >= 1")
		return ExitConfigOrInfra
	}

	dir := strings.TrimSpace(*evidenceDir)
	if dir == "" {
		dir = filepath.Join(".assay", "evidence")
	}

	removed, err := evidence.PruneRuns(dir, *keep)
	if err != nil {
		fmt.Fprintf(stderr, "gc failed: %v\n", err)
		return ExitConfigOrInfra
	}

	rep := GCReport{
		EvidenceDir: dir,
		Keep:        *keep,
		Removed:     removed,
	}
	if *jsonOut {
		return writeJSON(stdout, rep)
	}
	fmt.Fprintf(stdout, "Pruned %d old evidence run(s) from %s (kept newest %d)\n", removed, dir, *keep)
	return ExitOK
}
