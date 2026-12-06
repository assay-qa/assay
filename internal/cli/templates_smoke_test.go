package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/verifier"
)

func TestHeroStarterTemplatesValidateAndHybridExecute(t *testing.T) {
	templates := []string{
		filepath.Join("..", "..", "examples", "templates", "nextjs-auth-checkout", "auth-checkout.assay.json"),
		filepath.Join("..", "..", "examples", "templates", "linear-crud", "issue-crud.assay.json"),
		filepath.Join("..", "..", "examples", "templates", "electron-desktop-export", "desktop-export.assay.json"),
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps(append([]string{"validate", "--json"}, templates...), &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("validate hero templates failed (code=%d): stderr=%s stdout=%s", code, errBuf.String(), out.String())
	}

	// Execute the Electron desktop export template deterministically through HybridElectronBridge mocks.
	hybridPath := templates[2]
	raw, err := os.ReadFile(hybridPath)
	if err != nil {
		t.Fatalf("read hybrid template: %v", err)
	}
	var loaded spec.TestSpec
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatalf("unmarshal hybrid template: %v", err)
	}
	if loaded.Driver != "hybrid-electron" || len(loaded.Steps) != 4 {
		t.Fatalf("unexpected hybrid template shape: driver=%s steps=%d", loaded.Driver, len(loaded.Steps))
	}

	runnerFactory := func(cfg RunConfig) (runner.Runner, error) {
		return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
			if cfg.Driver != string(driver.TargetHybrid) {
				t.Fatalf("expected hybrid-electron driver, got %q", cfg.Driver)
			}
			steps := make([]runner.StepResult, 0, len(sp.Steps))
			for _, st := range sp.Steps {
				asserts := make([]verifier.AssertionResult, 0, len(st.Assertions))
				for _, a := range st.Assertions {
					asserts = append(asserts, verifier.AssertionResult{
						AssertionID: a.ID,
						Kind:        a.Kind,
						Mode:        a.Mode,
						Verdict:     verifier.VerdictPass,
					})
				}
				steps = append(steps, runner.StepResult{
					StepID:     st.ID,
					Order:      st.Order,
					Intent:     st.Intent,
					Action:     st.Action,
					Passed:     true,
					Assertions: asserts,
				})
			}
			return runner.RunResult{
				RunID:       "run_tpl_hybrid_1",
				TestID:      sp.ID,
				SpecFile:    cfg.SpecFile,
				FinalState:  runner.StatePassRecord,
				Passed:      true,
				StepsPassed: len(sp.Steps),
				StepsTotal:  len(sp.Steps),
				Steps:       steps,
			}, nil
		}), nil
	}

	out.Reset()
	errBuf.Reset()
	acPath := filepath.Join("..", "..", "examples", "templates", "ac-checklist.json")
	code = ExecuteWithDeps([]string{"run", "--ac-file", acPath, "--json", hybridPath}, &out, &errBuf, Dependencies{
		RunnerFactory: runnerFactory,
	})
	if code != ExitOK {
		t.Fatalf("expected exit 0 executing hybrid template, got %d (stderr=%s)", code, errBuf.String())
	}

	var rep RunReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode RunReport: %v\nraw=%s", err, out.String())
	}
	if !rep.AllPassed || rep.PassedSpecs != 1 || rep.TotalCostUSD != 0 {
		t.Fatalf("unexpected RunReport: %+v", rep)
	}
	if len(rep.Results) != 1 || !strings.EqualFold(rep.Results[0].TestID, "tpl_electron_desktop_export") {
		t.Fatalf("unexpected Results: %+v", rep.Results)
	}
}
