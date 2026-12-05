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
	"github.com/assay-qa/assay/internal/explore"
	"github.com/assay-qa/assay/internal/spec"
)

type cliExploreDriver struct {
	currentURL string
	snapshots  map[string]string
}

func (d *cliExploreDriver) ConfigureSession(driver.SessionConfig)          {}
func (d *cliExploreDriver) OpenSession(context.Context, string) error      { return nil }
func (d *cliExploreDriver) CloseSession(context.Context, string) error     { return nil }
func (d *cliExploreDriver) CurrentURL(context.Context) (string, error)     { return d.currentURL, nil }
func (d *cliExploreDriver) CompactSnapshot(context.Context) (string, error) {
	return d.snapshots[d.currentURL], nil
}
func (d *cliExploreDriver) ExecuteStep(_ context.Context, st spec.Step) (driver.ActionResult, error) {
	if st.Input != nil && st.Input.URL != "" {
		d.currentURL = st.Input.URL
	}
	return driver.ActionResult{OK: true, Disposition: driver.Disposition{Delivery: "delivered", Retry: driver.RetrySafe}}, nil
}

func TestExploreCLIDiscoversAndWritesValidatedDrafts(t *testing.T) {
	tmpDir := t.TempDir()
	outDir := filepath.Join(tmpDir, "explored")

	drv := &cliExploreDriver{
		snapshots: map[string]string{
			"https://staging.example.com/":         `- link "Checkout" [href=/checkout] [testid=go-checkout]`,
			"https://staging.example.com/checkout": `- button "Complete Order" [testid=complete-order]`,
		},
	}

	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{
		"explore",
		"--url", "https://staging.example.com",
		"--allowed-domains", "staging.example.com",
		"--max-steps", "5",
		"--max-depth", "2",
		"--out-dir", outDir,
		"--json",
	}, &out, &errBuf, Dependencies{ExploreDriver: drv})
	if code != ExitOK {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
	}

	var res explore.Result
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode explore JSON: %v", err)
	}
	if res.StepsTaken != 2 || len(res.Candidates) != 2 {
		t.Fatalf("expected 2 steps and 2 candidates, got %+v", res)
	}

	for _, c := range res.Candidates {
		if c.WrittenPath == "" {
			t.Fatalf("expected WrittenPath on candidate %+v", c)
		}
		if _, err := os.Stat(c.WrittenPath); err != nil {
			t.Fatalf("missing written file %s: %v", c.WrittenPath, err)
		}
		var vOut, vErr bytes.Buffer
		if vCode := ExecuteWithDeps([]string{"validate", c.WrittenPath}, &vOut, &vErr, Dependencies{}); vCode != ExitOK {
			t.Fatalf("explored draft %s failed assay validate: %s", c.WrittenPath, vErr.String())
		}
	}
}

func TestExploreCLIMissingAllowedDomainsFailsWithPolicyError(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"explore", "--url", "https://staging.example.com"}, &out, &errBuf, Dependencies{})
	if code != ExitConfigOrInfra || !strings.Contains(errBuf.String(), driver.ErrCodeDriverPolicy) {
		t.Fatalf("expected exit %d with %s, got code=%d stderr=%s", ExitConfigOrInfra, driver.ErrCodeDriverPolicy, code, errBuf.String())
	}
}
