package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Exporter receives completed span batches from Tracer.Flush / Tracer.Shutdown.
type Exporter interface {
	ExportSpans(ctx context.Context, serviceName, serviceVersion string, spans []SpanRecord) error
	Shutdown(ctx context.Context) error
}

// MemoryExporter captures exported spans in memory for deterministic verification in tests.
type MemoryExporter struct {
	mu    sync.Mutex
	spans []SpanRecord
}

// ExportSpans appends spans to the in-memory slice.
func (m *MemoryExporter) ExportSpans(_ context.Context, _, _ string, spans []SpanRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sp := range spans {
		copied := sp
		if len(sp.Attributes) > 0 {
			copied.Attributes = make(map[string]any, len(sp.Attributes))
			for k, v := range sp.Attributes {
				copied.Attributes[k] = v
			}
		}
		m.spans = append(m.spans, copied)
	}
	return nil
}

// Shutdown implements Exporter.
func (m *MemoryExporter) Shutdown(context.Context) error { return nil }

// Spans returns a snapshot copy of all captured spans.
func (m *MemoryExporter) Spans() []SpanRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SpanRecord, len(m.spans))
	copy(out, m.spans)
	return out
}

// JSONLExporter writes one JSON-encoded SpanRecord per line to a local file (--trace-out).
type JSONLExporter struct {
	mu   sync.Mutex
	path string
	file *os.File
}

// NewJSONLExporter creates parent directories and opens path for appending/writing JSONL spans.
func NewJSONLExporter(path string) (*JSONLExporter, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, fmt.Errorf("trace-out path must not be empty")
	}
	dir := filepath.Dir(trimmed)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create trace-out dir: %w", err)
		}
	}
	f, err := os.OpenFile(trimmed, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open trace-out file %s: %w", trimmed, err)
	}
	return &JSONLExporter{path: trimmed, file: f}, nil
}

// ExportSpans encodes each span as a single JSON line.
func (e *JSONLExporter) ExportSpans(_ context.Context, _, _ string, spans []SpanRecord) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.file == nil {
		return fmt.Errorf("trace-out file %s is closed", e.path)
	}
	for _, sp := range spans {
		line, err := json.Marshal(sp)
		if err != nil {
			return fmt.Errorf("marshal span %s: %w", sp.Name, err)
		}
		if _, err := e.file.Write(append(line, '\n')); err != nil {
			return fmt.Errorf("write span to %s: %w", e.path, err)
		}
	}
	return nil
}

// Shutdown closes the underlying trace file cleanly.
func (e *JSONLExporter) Shutdown(context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.file == nil {
		return nil
	}
	err := e.file.Close()
	e.file = nil
	return err
}

// OTLPHTTPExporter exports spans using the OpenTelemetry OTLP/HTTP JSON protocol (/v1/traces).
type OTLPHTTPExporter struct {
	endpoint string
	headers  map[string]string
	client   *http.Client
}

// NewOTLPHTTPExporter validates endpoint, appends /v1/traces when absent, and constructs an exporter.
func NewOTLPHTTPExporter(endpoint string, headers map[string]string, client *http.Client) (*OTLPHTTPExporter, error) {
	norm, err := normalizeOTLPTracesEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	copiedHeaders := make(map[string]string, len(headers))
	for k, v := range headers {
		copiedHeaders[k] = v
	}
	return &OTLPHTTPExporter{
		endpoint: norm,
		headers:  copiedHeaders,
		client:   client,
	}, nil
}

// Endpoint returns the resolved OTLP/HTTP traces URL.
func (e *OTLPHTTPExporter) Endpoint() string {
	return e.endpoint
}

// ExportSpans serializes spans in OTLP/HTTP JSON ExportTraceServiceRequest format and POSTs them.
func (e *OTLPHTTPExporter) ExportSpans(ctx context.Context, serviceName, serviceVersion string, spans []SpanRecord) error {
	if len(spans) == 0 {
		return nil
	}
	payload := buildOTLPTracePayload(serviceName, serviceVersion, spans)
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal OTLP payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create OTLP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("post OTLP spans to %s: %w", e.endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("OTLP collector %s returned HTTP %d: %s", e.endpoint, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// Shutdown implements Exporter.
func (e *OTLPHTTPExporter) Shutdown(context.Context) error { return nil }

func normalizeOTLPTracesEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("OTLP endpoint must not be empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid OTLP endpoint %q: expected http:// or https:// URL", raw)
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(cleanPath, "/v1/traces") {
		u.Path = cleanPath + "/v1/traces"
	}
	return u.String(), nil
}

type otlpExportTraceRequest struct {
	ResourceSpans []otlpResourceSpan `json:"resourceSpans"`
}

type otlpResourceSpan struct {
	Resource   otlpResource    `json:"resource"`
	ScopeSpans []otlpScopeSpan `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpScopeSpan struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	Kind              int            `json:"kind"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Status            otlpStatus     `json:"status"`
}

type otlpStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string  `json:"stringValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

func buildOTLPTracePayload(serviceName, serviceVersion string, spans []SpanRecord) otlpExportTraceRequest {
	resAttrs := []otlpKeyValue{
		toOTLPKV("service.name", serviceName),
	}
	if serviceVersion != "" {
		resAttrs = append(resAttrs, toOTLPKV("service.version", serviceVersion))
	}

	outSpans := make([]otlpSpan, 0, len(spans))
	for _, sp := range spans {
		attrs := make([]otlpKeyValue, 0, len(sp.Attributes))
		if len(sp.Attributes) > 0 {
			keys := make([]string, 0, len(sp.Attributes))
			for k := range sp.Attributes {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				attrs = append(attrs, toOTLPKV(k, sp.Attributes[k]))
			}
		}

		statusCode := 0
		switch sp.Status {
		case StatusOK:
			statusCode = 1
		case StatusError:
			statusCode = 2
		}

		outSpans = append(outSpans, otlpSpan{
			TraceID:           sp.TraceID,
			SpanID:            sp.SpanID,
			ParentSpanID:      sp.ParentSpanID,
			Name:              sp.Name,
			Kind:              1, // SPAN_KIND_INTERNAL
			StartTimeUnixNano: strconv.FormatInt(sp.StartTimeUnixNano, 10),
			EndTimeUnixNano:   strconv.FormatInt(sp.EndTimeUnixNano, 10),
			Attributes:        attrs,
			Status: otlpStatus{
				Code:    statusCode,
				Message: sp.StatusMessage,
			},
		})
	}

	return otlpExportTraceRequest{
		ResourceSpans: []otlpResourceSpan{{
			Resource: otlpResource{Attributes: resAttrs},
			ScopeSpans: []otlpScopeSpan{{
				Scope: otlpScope{
					Name:    "github.com/assay-qa/assay/internal/telemetry",
					Version: serviceVersion,
				},
				Spans: outSpans,
			}},
		}},
	}
}

func toOTLPKV(key string, val any) otlpKeyValue {
	kv := otlpKeyValue{Key: key}
	switch v := val.(type) {
	case string:
		kv.Value.StringValue = &v
	case bool:
		kv.Value.BoolValue = &v
	case int:
		s := strconv.Itoa(v)
		kv.Value.IntValue = &s
	case int64:
		s := strconv.FormatInt(v, 10)
		kv.Value.IntValue = &s
	case float64:
		kv.Value.DoubleValue = &v
	case float32:
		f := float64(v)
		kv.Value.DoubleValue = &f
	default:
		s := fmt.Sprintf("%v", v)
		kv.Value.StringValue = &s
	}
	return kv
}
