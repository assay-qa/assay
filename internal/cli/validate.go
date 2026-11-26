package cli

import (
	"flag"
	"fmt"
	"io"

	"github.com/assay-qa/assay/internal/spec"
)

// ValidateFileResult summarizes schema validation for one file.
type ValidateFileResult struct {
	File   string                 `json:"file"`
	Valid  bool                   `json:"valid"`
	Code   string                 `json:"code,omitempty"`
	Errors []spec.ValidationError `json:"errors,omitempty"`
}

// ValidateReport aggregates results across all validated spec files.
type ValidateReport struct {
	AllValid bool                 `json:"allValid"`
	Results  []ValidateFileResult `json:"results"`
}

func runValidate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	files := fs.Args()
	if len(files) == 0 {
		fmt.Fprintln(stderr, "Usage: assay validate [--json] <file...>")
		return ExitConfigOrInfra
	}

	report := ValidateReport{
		AllValid: true,
		Results:  make([]ValidateFileResult, 0, len(files)),
	}

	for _, path := range files {
		s, err := spec.LoadFile(path)
		if err != nil {
			report.AllValid = false
			report.Results = append(report.Results, ValidateFileResult{
				File:   path,
				Valid:  false,
				Code:   "ASY-SCHEMA-001",
				Errors: []spec.ValidationError{{Path: "/", Message: err.Error()}},
			})
			continue
		}
		if verrs := spec.Validate(s); len(verrs) > 0 {
			report.AllValid = false
			report.Results = append(report.Results, ValidateFileResult{
				File:   path,
				Valid:  false,
				Code:   "ASY-SCHEMA-001",
				Errors: verrs,
			})
			continue
		}
		report.Results = append(report.Results, ValidateFileResult{
			File:  path,
			Valid: true,
		})
	}

	if *jsonOut {
		if code := writeJSON(stdout, report); code != ExitOK {
			return code
		}
	} else {
		for _, r := range report.Results {
			if r.Valid {
				fmt.Fprintf(stdout, "PASS  %s (assay.test.v1)\n", r.File)
				continue
			}
			fmt.Fprintf(stderr, "FAIL  %s [%s]\n", r.File, r.Code)
			for _, e := range r.Errors {
				fmt.Fprintf(stderr, "  - %s\n", e.Error())
			}
		}
	}

	if !report.AllValid {
		return ExitConfigOrInfra
	}
	return ExitOK
}
