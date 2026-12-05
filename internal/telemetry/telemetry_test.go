package telemetry

import (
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
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNopTracerZeroOverheadAndNoNetwork(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusOK)
			return rec.Result(), nil
		}),
	}

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	tr, err := NewTracer(Options{
		ReadEnv:    true,
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("NewTracer: %v", err)
	}
	if tr.Enabled() {
		t.Fatalf("expected disabled NopTracer when no endpoint/trace-out configured")
	}

	ctx, sp := tr.StartSpan(context.Background(), "assay.run", map[string]any{AttrRunID: "run_1"})
	if sp != nil {
		t.Fatalf("expected nil span on disabled tracer")
	}
	// Methods on nil span must be safe no-ops.
	sp.SetAttribute(AttrAIInvoked, false)
	sp.SetStatus(StatusOK, "ok")
	sp.End()
	if got := SpanFromContext(ctx); got != nil {
		t.Fatalf("expected nil span in context, got %+v", got)
	}
	if err := tr.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls on disabled tracer, got %d", hits.Load())
	}
}

func TestTracerParentChildCorrelationAndCanonicalAttributes(t *testing.T) {
	mem := &MemoryExporter{}
	tr, err := NewTracer(Options{
		ServiceName:    "assay-test",
		ServiceVersion: "1.2.3",
		Exporters:      []Exporter{mem},
	})
	if err != nil {
		t.Fatalf("NewTracer: %v", err)
	}

	runCtx, runSpan := tr.StartSpan(context.Background(), "assay.run", map[string]any{
		AttrRunID:  "run_123",
		AttrTestID: "tst_checkout",
		AttrDriver: "web",
	})
	stepCtx, stepSpan := tr.StartSpan(runCtx, "assay.step", map[string]any{
		AttrRunID:  "run_123",
		AttrTestID: "tst_checkout",
		AttrStepID: "step_1",
		AttrDriver: "web",
	})
	_, modelSpan := tr.StartSpan(stepCtx, "assay.model.invoke", map[string]any{
		AttrAIInvoked: true,
		AttrRoleID:    "ROLE-04",
		AttrModelID:   "qwen3.5:9b",
		AttrTokensIn:  320,
		AttrTokensOut: 48,
		AttrCostUSD:   0.00042,
	})
	modelSpan.SetStatus(StatusOK, "")
	modelSpan.End()

	stepSpan.SetAttribute(AttrAIInvoked, true)
	stepSpan.SetStatus(StatusOK, "")
	stepSpan.End()

	runSpan.SetAttribute(AttrAIInvoked, true)
	runSpan.SetAttribute(AttrCostUSD, 0.00042)
	runSpan.SetStatus(StatusOK, "")
	runSpan.End()

	if err := tr.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	spans := mem.Spans()
	if len(spans) != 3 {
		t.Fatalf("expected 3 exported spans, got %d", len(spans))
	}

	byName := make(map[string]SpanRecord, len(spans))
	for _, s := range spans {
		byName[s.Name] = s
	}

	runRec := byName["assay.run"]
	stepRec := byName["assay.step"]
	modelRec := byName["assay.model.invoke"]

	if runRec.TraceID == "" || stepRec.TraceID != runRec.TraceID || modelRec.TraceID != runRec.TraceID {
		t.Fatalf("expected shared TraceID across spans, got run=%q step=%q model=%q", runRec.TraceID, stepRec.TraceID, modelRec.TraceID)
	}
	if runRec.ParentSpanID != "" {
		t.Fatalf("expected empty parentSpanId on root span, got %q", runRec.ParentSpanID)
	}
	if stepRec.ParentSpanID != runRec.SpanID {
		t.Fatalf("expected step parentSpanId=%q, got %q", runRec.SpanID, stepRec.ParentSpanID)
	}
	if modelRec.ParentSpanID != stepRec.SpanID {
		t.Fatalf("expected model parentSpanId=%q, got %q", stepRec.SpanID, modelRec.ParentSpanID)
	}
	if modelRec.Attributes[AttrRoleID] != "ROLE-04" || modelRec.Attributes[AttrModelID] != "qwen3.5:9b" {
		t.Fatalf("missing role/model attrs: %+v", modelRec.Attributes)
	}
	if modelRec.Attributes[AttrTokensIn] != 320 || modelRec.Attributes[AttrTokensOut] != 48 {
		t.Fatalf("unexpected token attrs: %+v", modelRec.Attributes)
	}
}

func TestOTLPHTTPAndJSONLExporters(t *testing.T) {
	var capturedPath string
	var capturedBody []byte
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			capturedPath = r.URL.Path
			capturedBody, _ = io.ReadAll(r.Body)
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusAccepted)
			_, _ = rec.WriteString(`{}`)
			return rec.Result(), nil
		}),
	}

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel.local:4318")
	traceFile := filepath.Join(t.TempDir(), "traces", "spans.jsonl")

	tr, err := NewTracer(Options{
		ServiceName:    "assay-cli",
		ServiceVersion: "0.9.0",
		TraceOutPath:   traceFile,
		ReadEnv:        true,
		HTTPClient:     client,
	})
	if err != nil {
		t.Fatalf("NewTracer: %v", err)
	}

	_, sp := tr.StartSpan(context.Background(), "assay.run", map[string]any{
		AttrRunID:     "run_otlp",
		AttrTestID:    "tst_otlp",
		AttrDriver:    "web",
		AttrAIInvoked: false,
		AttrCostUSD:   0.0,
	})
	sp.SetStatus(StatusOK, "")
	sp.End()

	if err := tr.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if capturedPath != "/v1/traces" {
		t.Fatalf("expected /v1/traces path, got %q", capturedPath)
	}
	var otlp otlpExportTraceRequest
	if err := json.Unmarshal(capturedBody, &otlp); err != nil {
		t.Fatalf("unmarshal OTLP payload: %v (raw=%s)", err, string(capturedBody))
	}
	if len(otlp.ResourceSpans) != 1 || len(otlp.ResourceSpans[0].ScopeSpans) != 1 || len(otlp.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
		t.Fatalf("unexpected OTLP structure: %+v", otlp)
	}
	gotSpan := otlp.ResourceSpans[0].ScopeSpans[0].Spans[0]
	if gotSpan.Name != "assay.run" || gotSpan.Status.Code != 1 {
		t.Fatalf("unexpected exported OTLP span: %+v", gotSpan)
	}

	rawJSONL, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read JSONL trace file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawJSONL)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSONL line, got %d (%q)", len(lines), string(rawJSONL))
	}
	var rec SpanRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("unmarshal JSONL record: %v", err)
	}
	if rec.Attributes[AttrTestID] != "tst_otlp" {
		t.Fatalf("expected %s=tst_otlp in JSONL, got %+v", AttrTestID, rec.Attributes)
	}
}
