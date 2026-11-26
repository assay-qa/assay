package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionJSON(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"version", "--json"}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"version"`) {
		t.Fatalf("expected version JSON output, got %q", out.String())
	}
}

func TestDoctorMissingAndPresent(t *testing.T) {
	t.Run("ready_when_agent_browser_present", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			LookPath: func(file string) (string, error) {
				if file == "agent-browser" {
					return "/usr/local/bin/agent-browser", nil
				}
				return "", errors.New("not found")
			},
		}
		code := ExecuteWithDeps([]string{"doctor", "--json"}, &out, &errBuf, deps)
		if code != ExitOK {
			t.Fatalf("expected exit 0 when required driver present, got %d", code)
		}
		var rep DoctorReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("invalid doctor JSON: %v", err)
		}
		if !rep.Ready {
			t.Fatalf("expected Ready=true, got %+v", rep)
		}
	})

	t.Run("not_ready_when_required_missing", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		deps := Dependencies{
			LookPath: func(file string) (string, error) {
				return "", errors.New("not found")
			},
		}
		code := ExecuteWithDeps([]string{"doctor", "--json"}, &out, &errBuf, deps)
		if code != ExitConfigOrInfra {
			t.Fatalf("expected exit %d when agent-browser missing, got %d", ExitConfigOrInfra, code)
		}
	})
}

func TestValidateValidAndInvalid(t *testing.T) {
	validPath := filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json")
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"validate", validPath}, &out, &errBuf, Dependencies{})
	if code != ExitOK {
		t.Fatalf("expected valid spec exit 0, got %d (stderr=%s)", code, errBuf.String())
	}

	tmpDir := t.TempDir()
	badFile := filepath.Join(tmpDir, "bad.assay.json")
	if err := os.WriteFile(badFile, []byte(`{"schemaVersion":"assay.test.v1","id":"x","title":"t","driver":"web","steps":[]}`), 0o600); err != nil {
		t.Fatalf("write temp bad spec: %v", err)
	}

	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{"validate", "--json", badFile}, &out, &errBuf, Dependencies{})
	if code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for invalid spec, got %d", ExitConfigOrInfra, code)
	}
	if !strings.Contains(out.String(), `"ASY-SCHEMA-001"`) {
		t.Fatalf("expected ASY-SCHEMA-001 in validate output, got %q", out.String())
	}
}

func TestUnknownAndPlannedCommands(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := ExecuteWithDeps([]string{"run"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for planned stub, got %d", ExitConfigOrInfra, code)
	}
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"bogus"}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected exit %d for unknown command, got %d", ExitConfigOrInfra, code)
	}
}
