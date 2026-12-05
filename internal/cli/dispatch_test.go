package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/studio"
)

func TestDefaultRunnerFactoryDispatchByDriver(t *testing.T) {
	cases := []struct {
		name       string
		driverKind string
		wantErr    bool
	}{
		{name: "web_default", driverKind: ""},
		{name: "web_explicit", driverKind: "web"},
		{name: "desktop", driverKind: "desktop"},
		{name: "hybrid_electron", driverKind: "hybrid-electron"},
		{name: "unsupported", driverKind: "mobile-unknown", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := defaultRunnerFactory(RunConfig{
				Driver:        tc.driverKind,
				BrowserBinary: "agent-browser",
				DesktopBinary: "agent-desktop",
				Timeout:       5 * time.Second,
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for unsupported driver %q", tc.driverKind)
				}
				return
			}
			if err != nil || r == nil {
				t.Fatalf("defaultRunnerFactory(%q) failed: r=%v err=%v", tc.driverKind, r, err)
			}
		})
	}
}

func TestRunDriverBinaryResolutionAndHybridDispatch(t *testing.T) {
	t.Run("desktop_spec_only_requires_agent_desktop", func(t *testing.T) {
		specPath := filepath.Join(t.TempDir(), "desk.assay.json")
		writeTestFile(t, specPath, `{
  "schemaVersion": "assay.test.v1",
  "id": "tst_desk_bin",
  "title": "Desktop binary check",
  "driver": "desktop",
  "steps": [{"id":"s1","order":1,"intent":"Launch app","driverTarget":"desktop","action":"launch","input":{"app":"SampleApp"}}]
}`)

		// Missing agent-desktop -> ExitConfigOrInfra (2) with install hint.
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", "--json", specPath}, &out, &errBuf, Dependencies{
			LookPath: func(bin string) (string, error) {
				if bin == "agent-browser" {
					return "/usr/local/bin/agent-browser", nil
				}
				return "", errors.New("not found")
			},
		})
		if code != ExitConfigOrInfra || !strings.Contains(errBuf.String(), "agent-desktop") {
			t.Fatalf("expected ExitConfigOrInfra mentioning agent-desktop, got code=%d stderr=%q", code, errBuf.String())
		}

		// With only agent-desktop present (no agent-browser) -> passes prerequisite check.
		browserBin, desktopBin, err := resolveDriverBinaries(func(bin string) (string, error) {
			if bin == "agent-desktop" {
				return "/usr/local/bin/agent-desktop", nil
			}
			return "", errors.New("not found")
		}, false, true)
		if err != nil || browserBin != "" || desktopBin != "/usr/local/bin/agent-desktop" {
			t.Fatalf("expected desktop-only lookup success, got browser=%q desktop=%q err=%v", browserBin, desktopBin, err)
		}
	})

	t.Run("hybrid_electron_example_requires_both_binaries_and_forwards_driver", func(t *testing.T) {
		hybridSpec := filepath.Join("..", "..", "examples", "hybrid-electron-export.assay.json")

		// Missing agent-desktop fails fast before execution.
		var out, errBuf bytes.Buffer
		code := ExecuteWithDeps([]string{"run", hybridSpec}, &out, &errBuf, Dependencies{
			LookPath: func(bin string) (string, error) {
				if bin == "agent-browser" {
					return "/usr/local/bin/agent-browser", nil
				}
				return "", errors.New("not found")
			},
		})
		if code != ExitConfigOrInfra || !strings.Contains(errBuf.String(), "agent-desktop") {
			t.Fatalf("expected ExitConfigOrInfra for missing agent-desktop on hybrid spec, got code=%d stderr=%q", code, errBuf.String())
		}

		// Injected RunnerFactory verifies Driver="hybrid-electron" reaches factory.
		var seenDriver string
		out.Reset()
		errBuf.Reset()
		code = ExecuteWithDeps([]string{"run", "--json", hybridSpec}, &out, &errBuf, Dependencies{
			RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
				seenDriver = cfg.Driver
				return runnerFunc(func(_ context.Context, sp *spec.TestSpec) (runner.RunResult, error) {
					return runner.RunResult{
						RunID:      "run_hyb_1",
						TestID:     sp.ID,
						SpecFile:   cfg.SpecFile,
						FinalState: runner.StatePassRecord,
						Passed:     true,
						StepsTotal: len(sp.Steps),
					}, nil
				}), nil
			},
		})
		if code != ExitOK || seenDriver != string(driver.TargetHybrid) {
			t.Fatalf("expected exit 0 with Driver=hybrid-electron, got code=%d seenDriver=%q stderr=%q", code, seenDriver, errBuf.String())
		}

		var rep RunReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal RunReport: %v", err)
		}
		if !rep.AllPassed || rep.PassedSpecs != 1 {
			t.Fatalf("unexpected RunReport: %+v", rep)
		}
	})

	t.Run("studio_runner_factory_dispatches_desktop_and_hybrid", func(t *testing.T) {
		lookDesktopOnly := func(bin string) (string, error) {
			if bin == "agent-desktop" {
				return "/usr/local/bin/agent-desktop", nil
			}
			return "", errors.New("not found")
		}

		studioFactory := buildStudioRunnerFactory(Dependencies{LookPath: lookDesktopOnly})

		r, err := studioFactory(studio.RunConfig{Driver: "desktop", Timeout: 5 * time.Second})
		if err != nil || r == nil {
			t.Fatalf("expected studio desktop factory to succeed with only agent-desktop, got err=%v", err)
		}
		if _, err := studioFactory(studio.RunConfig{Driver: "hybrid-electron", Timeout: 5 * time.Second}); err == nil {
			t.Fatal("expected studio hybrid factory to fail when agent-browser is missing")
		}
	})
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := writeFileAtomicCLI(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writeTestFile(%s): %v", path, err)
	}
}
