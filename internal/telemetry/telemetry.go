// Package telemetry implements zero-overhead OpenTelemetry span recording, OTLP/HTTP JSON export, and local JSONL trace capture (NFR-009, SRS §9, TSD §10.2).
package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/assay-qa/assay/internal/evidence"
)

// Canonical Assay OpenTelemetry attribute keys (NFR-009).
const (
	AttrRunID      = "assay.run_id"
	AttrTestID     = "assay.test_id"
	AttrStepID     = "assay.step_id"
	AttrDriver     = "assay.driver"
	AttrAIInvoked  = "assay.ai_invoked"
	AttrRoleID     = "assay.role_id"
	AttrModelID    = "assay.model_id"
	AttrTokensIn   = "assay.tokens_in"
	AttrTokensOut  = "assay.tokens_out"
	AttrCostUSD    = "assay.cost_usd"
	AttrProvider   = "assay.provider"
	AttrFinalState = "assay.final_state"
	AttrErrorCode  = "assay.error_code"
	AttrRetryCount = "assay.retry_count"
)

// StatusCode mirrors OpenTelemetry span status codes.
type StatusCode string

const (
	StatusUnset StatusCode = "UNSET"
	StatusOK    StatusCode = "OK"
	StatusError StatusCode = "ERROR"
)

// SpanContext identifies a span within a distributed trace.
type SpanContext struct {
	TraceID string `json:"traceId"`
	SpanID  string `json:"spanId"`
}

// IsValid reports whether both TraceID and SpanID are populated.
func (c SpanContext) IsValid() bool {
	return c.TraceID != "" && c.SpanID != ""
}

// SpanRecord represents a completed span ready for export or inspection.
type SpanRecord struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	StartTimeUnixNano int64          `json:"startTimeUnixNano"`
	EndTimeUnixNano   int64          `json:"endTimeUnixNano"`
	DurationMS        float64        `json:"durationMs"`
	Status            StatusCode     `json:"status"`
	StatusMessage     string         `json:"statusMessage,omitempty"`
	Attributes        map[string]any `json:"attributes,omitempty"`
}

// Options configures trace exporters and service metadata for NewTracer.
type Options struct {
	ServiceName    string
	ServiceVersion string
	OTLPEndpoint   string
	OTLPHeaders    map[string]string
	TraceOutPath   string
	ReadEnv        bool
	HTTPClient     *http.Client
	Exporters      []Exporter
}

// Tracer records correlated spans and exports them to configured backends.
// A nil or disabled Tracer is a zero-overhead no-op.
type Tracer struct {
	enabled        bool
	serviceName    string
	serviceVersion string
	exporters      []Exporter

	mu    sync.Mutex
	spans []SpanRecord
}

type spanCtxKey struct{}

// ContextWithSpan attaches s to ctx so child operations inherit trace/parent IDs.
func ContextWithSpan(ctx context.Context, s *Span) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, spanCtxKey{}, s)
}

// SpanFromContext returns the active parent Span in ctx, or nil when none exists.
func SpanFromContext(ctx context.Context) *Span {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(spanCtxKey{}).(*Span)
	return s
}

// NopTracer returns a disabled Tracer that performs zero allocations and zero I/O.
func NopTracer() *Tracer {
	return &Tracer{enabled: false}
}

// NewTracer constructs an enabled Tracer when OTLP, JSONL, or custom exporters are configured,
// and otherwise returns a zero-overhead NopTracer.
func NewTracer(opts Options) (*Tracer, error) {
	serviceName := strings.TrimSpace(opts.ServiceName)
	if serviceName == "" {
		serviceName = "assay"
	}
	serviceVersion := strings.TrimSpace(opts.ServiceVersion)

	endpoint := strings.TrimSpace(opts.OTLPEndpoint)
	if endpoint == "" && opts.ReadEnv {
		endpoint = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}
	traceOut := strings.TrimSpace(opts.TraceOutPath)

	var exporters []Exporter
	for _, exp := range opts.Exporters {
		if exp != nil {
			exporters = append(exporters, exp)
		}
	}

	if endpoint != "" {
		otlpExp, err := NewOTLPHTTPExporter(endpoint, opts.OTLPHeaders, opts.HTTPClient)
		if err != nil {
			return nil, err
		}
		exporters = append(exporters, otlpExp)
	}
	if traceOut != "" {
		jsonlExp, err := NewJSONLExporter(traceOut)
		if err != nil {
			return nil, err
		}
		exporters = append(exporters, jsonlExp)
	}

	if len(exporters) == 0 {
		return NopTracer(), nil
	}

	return &Tracer{
		enabled:        true,
		serviceName:    serviceName,
		serviceVersion: serviceVersion,
		exporters:      exporters,
	}, nil
}

// Enabled reports whether this Tracer records and exports spans.
func (t *Tracer) Enabled() bool {
	return t != nil && t.enabled
}

// StartSpan begins a child span (inheriting TraceID/ParentSpanID from ctx if present).
// When t is nil or disabled, StartSpan returns (ctx, nil) with zero overhead.
func (t *Tracer) StartSpan(ctx context.Context, name string, attrs map[string]any) (context.Context, *Span) {
	if t == nil || !t.enabled {
		return ctx, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	traceID := ""
	parentSpanID := ""
	if parent := SpanFromContext(ctx); parent != nil && parent.ctx.IsValid() {
		traceID = parent.ctx.TraceID
		parentSpanID = parent.ctx.SpanID
	}
	if traceID == "" {
		traceID = randomHex(16)
	}
	spanID := randomHex(8)

	copiedAttrs := make(map[string]any, len(attrs))
	for k, v := range attrs {
		if k != "" {
			copiedAttrs[k] = scrubSpanAttribute(k, v)
		}
	}

	s := &Span{
		tracer: t,
		ctx: SpanContext{
			TraceID: traceID,
			SpanID:  spanID,
		},
		parentSpanID: parentSpanID,
		name:         name,
		startTime:    time.Now().UTC(),
		status:       StatusUnset,
		attrs:        copiedAttrs,
	}
	return ContextWithSpan(ctx, s), s
}

func (t *Tracer) recordSpan(rec SpanRecord) {
	if t == nil || !t.enabled {
		return
	}
	t.mu.Lock()
	t.spans = append(t.spans, rec)
	t.mu.Unlock()
}

// Flush exports all completed spans buffered since the previous Flush.
func (t *Tracer) Flush(ctx context.Context) error {
	if t == nil || !t.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	t.mu.Lock()
	if len(t.spans) == 0 {
		t.mu.Unlock()
		return nil
	}
	batch := make([]SpanRecord, len(t.spans))
	copy(batch, t.spans)
	t.spans = nil
	t.mu.Unlock()

	var errs []error
	for _, exp := range t.exporters {
		if err := exp.ExportSpans(ctx, t.serviceName, t.serviceVersion, batch); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Shutdown flushes all pending spans and closes all exporters.
func (t *Tracer) Shutdown(ctx context.Context) error {
	if t == nil || !t.enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	if err := t.Flush(ctx); err != nil {
		errs = append(errs, err)
	}
	for _, exp := range t.exporters {
		if err := exp.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Span represents an active recorded span. All methods are safe on nil receivers.
type Span struct {
	tracer       *Tracer
	ctx          SpanContext
	parentSpanID string
	name         string
	startTime    time.Time

	mu        sync.Mutex
	ended     bool
	status    StatusCode
	statusMsg string
	attrs     map[string]any
}

// Context returns the SpanContext for correlation.
func (s *Span) Context() SpanContext {
	if s == nil {
		return SpanContext{}
	}
	return s.ctx
}

// SetAttribute sets one span attribute. No-op if s is nil or already ended.
func (s *Span) SetAttribute(key string, value any) {
	if s == nil || key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if s.attrs == nil {
		s.attrs = make(map[string]any)
	}
	s.attrs[key] = scrubSpanAttribute(key, value)
}

// SetAttributes sets multiple span attributes at once. No-op if s is nil or ended.
func (s *Span) SetAttributes(attrs map[string]any) {
	if s == nil || len(attrs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if s.attrs == nil {
		s.attrs = make(map[string]any, len(attrs))
	}
	for k, v := range attrs {
		if k != "" {
			s.attrs[k] = scrubSpanAttribute(k, v)
		}
	}
}

// SetStatus sets the terminal status code and optional message. No-op if s is nil or ended.
func (s *Span) SetStatus(code StatusCode, message string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.status = code
	if message != "" {
		scrubbed, _ := evidence.NewScrubber().ScrubText(message)
		s.statusMsg = scrubbed
	} else {
		s.statusMsg = ""
	}
}

func scrubSpanAttribute(key string, value any) any {
	if !strings.HasPrefix(key, "assay.tokens_") && !strings.HasPrefix(key, "assay.cost_") && evidence.IsSensitiveFieldKey(key) {
		return "[REDACTED]"
	}
	if str, ok := value.(string); ok && str != "" {
		scrubbed, _ := evidence.NewScrubber().ScrubText(str)
		return scrubbed
	}
	return value
}

// End finalizes the span and queues it on the parent Tracer. Safe to call multiple times or on nil.
func (s *Span) End() {
	if s == nil {
		return
	}
	endTime := time.Now().UTC()

	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	attrsCopy := make(map[string]any, len(s.attrs))
	for k, v := range s.attrs {
		attrsCopy[k] = v
	}
	status := s.status
	statusMsg := s.statusMsg
	s.mu.Unlock()

	if status == "" {
		status = StatusUnset
	}
	startNano := s.startTime.UnixNano()
	endNano := endTime.UnixNano()
	if endNano < startNano {
		endNano = startNano
	}
	rec := SpanRecord{
		TraceID:           s.ctx.TraceID,
		SpanID:            s.ctx.SpanID,
		ParentSpanID:      s.parentSpanID,
		Name:              s.name,
		StartTimeUnixNano: startNano,
		EndTimeUnixNano:   endNano,
		DurationMS:        float64(endNano-startNano) / float64(time.Millisecond),
		Status:            status,
		StatusMessage:     statusMsg,
		Attributes:        attrsCopy,
	}
	s.tracer.recordSpan(rec)
}

func randomHex(numBytes int) string {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format("20060102150405.000000")))[:numBytes*2]
	}
	return hex.EncodeToString(buf)
}
