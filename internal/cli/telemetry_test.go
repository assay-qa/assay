package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/runner"
	"github.com/assay-qa/assay/internal/spec"
	"github.com/assay-qa/assay/internal/telemetry"
	"github.com/assay-qa/assay/internal/verifier"
)

type cliTraceDriver struct{}

func (cliTraceDriver) Target() driver.Target                 { return driver.TargetWeb }
func (cliTraceDriver) ConfigureSession(driver.SessionConfig) {}
func (cliTraceDriver) OpenSession(context.Context, string) error {
	return nil
}
func (cliTraceDriver) CloseSession(context.Context, string) error {
	return nil
}
func (cliTraceDriver) Snapshot(context.Context) (string, error) {
	return `- button "Apply"`, nil
}
func (cliTraceDriver) ExecuteStep(context.Context, spec.Step) (driver.ActionResult, error) {
	return driver.ActionResult{OK: true, MatchedBy: "primary"}, nil
}

type cliTraceVerifier struct{}

func (cliTraceVerifier) EvaluateHard(context.Context, spec.Assertion) (verifier.AssertionResult, error) {
	return verifier.AssertionResult{AssertionID: "a1", Kind: "url_matches", Mode: "hard", Verdict: verifier.VerdictPass}, nil
}

func (cliTraceVerifier) EvaluateSoft(context.Context, spec.Assertion, string) (verifier.AssertionResult, error) {
	return verifier.AssertionResult{AssertionID: "a2", Mode: "soft", Verdict: verifier.VerdictPass}, nil
}

type cliRoundTrip func(*http.Request) (*http.Response, error)

func (f cliRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunCLITelemetryTraceOutAndOTLPEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	specPath := filepath.Join(tmpDir, "smoke.assay.json")
	specJSON := `{
		"schemaVersion": "assay.test.v1",
		"id": "tst_cli_trace",
		"title": "CLI Trace Test",
		"driver": "web",
		"steps": [{
			"id": "step_1",
			"order": 1,
			"intent": "Open page",
			"driverTarget": "web",
			"action": "open",
			"input": {"url": "https://example.local/"},
			"assertions": [{"id": "a1", "mode": "hard", "kind": "url_matches", "expected": "**/*"}]
		}]
	}`
	if err := os.WriteFile(specPath, []byte(specJSON), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	traceOutPath := filepath.Join(tmpDir, "traces.jsonl")
	var otlpCalls atomic.Int32
	var otlpPath string
	var otlpBody []byte

	deps := Dependencies{
		LookPath: func(name string) (string, error) { return "/usr/local/bin/" + name, nil },
		TelemetryHTTPClient: &http.Client{
			Transport: cliRoundTrip(func(r *http.Request) (*http.Response, error) {
				otlpCalls.Add(1)
				otlpPath = r.URL.Path
				otlpBody, _ = io.ReadAll(r.Body)
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			}),
		},
		RunnerFactory: func(cfg RunConfig) (runner.Runner, error) {
			return runner.NewDeterministicRunner(cliTraceDriver{}, cliTraceVerifier{}, runner.Options{
				SessionID: cfg.SessionID,
				SpecFile:  cfg.SpecFile,
				Tracer:    cfg.Tracer,
			}), nil
		},
	}

	// Default run without telemetry flags makes zero HTTP requests.
	var out, errBuf bytes.Buffer
	code := ExecuteWithDeps([]string{"run", "--json", specPath}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("expected ExitOK default run, got %d (stderr=%s)", code, errBuf.String())
	}
	if otlpCalls.Load() != 0 {
		t.Fatalf("expected 0 OTLP HTTP calls when disabled, got %d", otlpCalls.Load())
	}

	// With --otel-endpoint and --trace-out, both exporters receive correlated spans.
	out.Reset()
	errBuf.Reset()
	code = ExecuteWithDeps([]string{
		"run", "--otel-endpoint", "http://collector.local:4318", "--trace-out", traceOutPath, "--json", specPath,
	}, &out, &errBuf, deps)
	if code != ExitOK {
		t.Fatalf("expected ExitOK with telemetry enabled, got %d (stderr=%s)", code, errBuf.String())
	}
	if otlpCalls.Load() != 1 || otlpPath != "/v1/traces" || !strings.Contains(string(otlpBody), "tst_cli_trace") {
		t.Fatalf("unexpected OTLP export: calls=%d path=%q body=%s", otlpCalls.Load(), otlpPath, string(otlpBody))
	}

	raw, err := os.ReadFile(traceOutPath)
	if err != nil {
		t.Fatalf("read trace-out: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 spans (run + step) in %s, got %d", traceOutPath, len(lines))
	}
	var runRec, stepRec telemetry.SpanRecord
	for _, line := range lines {
		var sp telemetry.SpanRecord
		if err := json.Unmarshal([]byte(line), &sp); err != nil {
			t.Fatalf("unmarshal trace line: %v", err)
		}
		if sp.Name == "assay.run" {
			runRec = sp
		} else if sp.Name == "assay.step" {
			stepRec = sp
		}
	}
	if runRec.TraceID == "" || stepRec.TraceID != runRec.TraceID || stepRec.ParentSpanID != runRec.SpanID {
		t.Fatalf("expected correlated CLI run/step spans: run=%+v step=%+v", runRec, stepRec)
	}
}

func TestValidateCLIAssayConfigSchema(t *testing.T) {
	tmpDir := t.TempDir()
	validCfg := filepath.Join(tmpDir, "assay.config.json")
	if err := os.WriteFile(validCfg, []byte(`{
		"schemaVersion": "assay.config.v1",
		"providers": {"local": {"type": "ollama", "model": "qwen3.5:9b", "baseUrl": "http://127.0.0.1:11434"}},
		"roles": {"ROLE-05": {"primary": "local"}}
	}`), 0o600); err != nil {
		t.Fatalf("write valid config: %v", err)
	}

	var out, errBuf bytes.Buffer
	if code := ExecuteWithDeps([]string{"validate", validCfg}, &out, &errBuf, Dependencies{}); code != ExitOK {
		t.Fatalf("expected ExitOK for valid assay.config.json, got %d (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "assay.config.v1") {
		t.Fatalf("expected assay.config.v1 label in output, got %q", out.String())
	}

	badCfg := filepath.Join(tmpDir, "assay.config.json")
	_ = os.WriteFile(badCfg, []byte(`{
		"schemaVersion": "assay.config.v1",
		"providers": {"local": {"type": "invalid", "model": "x"}},
		"roles": {"ROLE-05": {"primary": "missing"}}
	}`), 0o600)
	out.Reset()
	errBuf.Reset()
	if code := ExecuteWithDeps([]string{"validate", "--json", badCfg}, &out, &errBuf, Dependencies{}); code != ExitConfigOrInfra {
		t.Fatalf("expected ExitConfigOrInfra (%d) for invalid assay.config.json, got %d", ExitConfigOrInfra, code)
	}
	if !strings.Contains(out.String(), "ASY-SCHEMA-001") || !strings.Contains(out.String(), "/providers/local/type") {
		t.Fatalf("expected ASY-SCHEMA-001 and field path in JSON report, got %s", out.String())
	}
}
