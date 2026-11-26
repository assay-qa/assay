package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
)

// LookPathFunc abstracts exec.LookPath so doctor checks can be unit tested cleanly.
type LookPathFunc func(file string) (string, error)

// CheckResult captures a single prerequisite check in `assay doctor`.
type CheckResult struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Found    bool   `json:"found"`
	Path     string `json:"path,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

// DoctorReport summarizes host readiness for Assay drivers and evidence capture.
type DoctorReport struct {
	Ready  bool          `json:"ready"`
	Checks []CheckResult `json:"checks"`
}

func runDoctor(args []string, stdout, stderr io.Writer, lookPath LookPathFunc) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	targets := []struct {
		name     string
		required bool
		hint     string
	}{
		{
			name:     "agent-browser",
			required: true,
			hint:     "Install web driver: npm install -g agent-browser",
		},
		{
			name:     "agent-desktop",
			required: false,
			hint:     "Optional (required for desktop/hybrid-electron): npm install -g agent-desktop",
		},
		{
			name:     "ffmpeg",
			required: false,
			hint:     "Optional (required for video & masked screenshot evidence): install ffmpeg on PATH",
		},
	}

	report := DoctorReport{
		Ready:  true,
		Checks: make([]CheckResult, 0, len(targets)),
	}
	for _, tgt := range targets {
		resolved, err := lookPath(tgt.name)
		found := err == nil && resolved != ""
		if tgt.required && !found {
			report.Ready = false
		}
		res := CheckResult{
			Name:     tgt.name,
			Required: tgt.required,
			Found:    found,
			Path:     resolved,
		}
		if !found {
			res.Hint = tgt.hint
		}
		report.Checks = append(report.Checks, res)
	}

	if *jsonOut {
		if code := writeJSON(stdout, report); code != ExitOK {
			return code
		}
	} else {
		fmt.Fprintln(stdout, "Assay Host Readiness Check")
		for _, c := range report.Checks {
			status := "MISSING (optional)"
			if c.Found {
				status = fmt.Sprintf("OK (%s)", c.Path)
			} else if c.Required {
				status = "MISSING (required)"
			}
			fmt.Fprintf(stdout, "  %-14s %s\n", c.Name+":", status)
			if c.Hint != "" {
				fmt.Fprintf(stdout, "    -> %s\n", c.Hint)
			}
		}
	}

	if !report.Ready {
		return ExitConfigOrInfra
	}
	return ExitOK
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return ExitConfigOrInfra
	}
	return ExitOK
}
