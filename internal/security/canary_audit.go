// Package security implements the automated NFR-007 zero-leak security canary audit suite
// across HAR logs, trace JSONL/logs, PNG screenshots, LLM prompts, OpenTelemetry OTLP spans,
// and Cloud WORM Audit Log entries (BR-014, NFR-007).
package security

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/cloud"
	"github.com/assay-qa/assay/internal/evidence"
	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/telemetry"
)

// SurfaceAuditResult captures leakage findings for one audited telemetry/evidence surface.
type SurfaceAuditResult struct {
	Surface        string   `json:"surface"`
	Passed         bool     `json:"passed"`
	CanariesTested int      `json:"canariesTested"`
	LeaksFound     int      `json:"leaksFound"`
	LeakedTokens   []string `json:"leakedTokens,omitempty"`
}

// AuditReport summarizes the complete NFR-007 zero-leak verification run.
type AuditReport struct {
	NFR007Passed  bool                 `json:"nfr007Passed"`
	TotalSurfaces int                  `json:"totalSurfaces"`
	TotalCanaries int                  `json:"totalCanaries"`
	LeaksFound    int                  `json:"leaksFound"`
	Surfaces      []SurfaceAuditResult `json:"surfaces"`
}

// RunCanaryZeroLeakAudit fuzzes all 6 sensitive Assay artifact & telemetry pipelines with unique
// credential canaries and verifies ZERO cleartext leakage across outputs (NFR-007).
func RunCanaryZeroLeakAudit(ctx context.Context) (AuditReport, error) {
	canaries := []string{
		"canary-pw-99182736",
		"sk_live_canary9988776655",
		"ghp_canary44556677889900",
		"bearer-canary-jwt-001122",
		"cookie-canary-sid-778899",
		"apikey-canary-qparam-3344",
	}

	tmpDir, err := os.MkdirTemp("", "assay-nfr007-audit-*")
	if err != nil {
		return AuditReport{}, err
	}
	defer os.RemoveAll(tmpDir)

	scrubber := evidence.NewScrubber()
	var results []SurfaceAuditResult

	// Surface 1: HAR Network Log Scrubbing
	harInput := fmt.Sprintf(`{
		"log": {
			"entries": [{
				"request": {
					"url": "https://app.example.com/login?api_key=%s&token=%s",
					"headers": [
						{"name": "Authorization", "value": "Bearer %s"},
						{"name": "Cookie", "value": "%s"},
						{"name": "X-Api-Key", "value": "%s"}
					],
					"postData": {
						"text": "{\"username\":\"qa@example.com\",\"password\":\"%s\",\"secret\":\"%s\"}"
					}
				},
				"response": {
					"headers": [{"name": "Set-Cookie", "value": "%s"}],
					"content": {"text": "{\"token\":\"%s\",\"api_key\":\"%s\"}"}
				}
			}]
		}
	}`, canaries[5], canaries[3], canaries[3], canaries[4], canaries[1], canaries[0], canaries[2], canaries[4], canaries[3], canaries[5])
	inHAR := filepath.Join(tmpDir, "raw.har")
	outHAR := filepath.Join(tmpDir, "scrubbed.har")
	if err := os.WriteFile(inHAR, []byte(harInput), 0o600); err != nil {
		return AuditReport{}, err
	}
	if _, harErr := scrubber.ScrubHAR(ctx, inHAR, outHAR); harErr != nil {
		return AuditReport{}, fmt.Errorf("scrub HAR: %w", harErr)
	}
	scrubbedHAR, _ := os.ReadFile(outHAR)
	results = append(results, checkNoCanaries("har_network_log", string(scrubbedHAR), canaries))

	// Surface 2: Trace / Console / Error Log Scrubbing
	traceLog := strings.Join([]string{
		`{"event":"req","Authorization":"Bearer ` + canaries[3] + `","password":"` + canaries[0] + `"}`,
		`{"event":"err","msg":"failed with token ` + canaries[1] + ` and ` + canaries[2] + `"}`,
		`{"event":"nav","url":"https://app.example.com/cb?api_key=` + canaries[5] + `","Cookie":"` + canaries[4] + `"}`,
	}, "\n")
	scrubbedTrace, _ := scrubber.ScrubText(traceLog)
	results = append(results, checkNoCanaries("trace_jsonl_and_logs", scrubbedTrace, canaries))

	// Surface 3: Screenshot Masked Secret Bounding Box Verification (pixel overwrite)
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	canaryBlue := color.RGBA{R: 12, G: 134, B: 245, A: 255}
	for y := 20; y < 50; y++ {
		for x := 30; x < 90; x++ {
			img.Set(x, y, canaryBlue)
		}
	}
	var srcPNG bytes.Buffer
	_ = png.Encode(&srcPNG, img)
	inPNG := filepath.Join(tmpDir, "raw.png")
	outPNG := filepath.Join(tmpDir, "masked.png")
	if err := os.WriteFile(inPNG, srcPNG.Bytes(), 0o600); err != nil {
		return AuditReport{}, err
	}
	boxesMasked, maskErr := scrubber.MaskScreenshot(ctx, inPNG, outPNG, []evidence.SecretBox{
		{X: 28, Y: 18, Width: 64, Height: 34},
	})
	if maskErr != nil {
		return AuditReport{}, fmt.Errorf("mask PNG: %w", maskErr)
	}
	maskedBytes, _ := os.ReadFile(outPNG)
	decodedMasked, decErr := png.Decode(bytes.NewReader(maskedBytes))
	if decErr != nil {
		return AuditReport{}, fmt.Errorf("decode masked PNG: %w", decErr)
	}
	pixelLeaks := 0
	for y := 20; y < 50; y++ {
		for x := 30; x < 90; x++ {
			r, g, b, _ := decodedMasked.At(x, y).RGBA()
			if r != 0 || g != 0 || b != 0 {
				pixelLeaks++
			}
		}
	}
	pngRes := SurfaceAuditResult{
		Surface:        "screenshot_secret_mask",
		Passed:         boxesMasked == 1 && pixelLeaks == 0,
		CanariesTested: 1,
		LeaksFound:     pixelLeaks,
	}
	if pixelLeaks > 0 {
		pngRes.LeakedTokens = []string{"unmasked_secret_pixels"}
	}
	results = append(results, pngRes)

	// Surface 4: Untrusted LLM Prompt Packaging + Pre-Send Scrubbing
	rawPromptPayload := map[string]any{
		"domSnippet": "User token: Bearer " + canaries[3],
		"harSnippet": "password=" + canaries[0] + "&api_key=" + canaries[5],
		"headerLeak": "x-api-key: " + canaries[1] + " " + canaries[2] + " cookie: " + canaries[4],
	}
	scrubbedObj, _ := scrubber.ScrubJSONValue(rawPromptPayload)
	wrapped, _, wErr := model.WrapUntrustedEvidence("https://app.example.com", scrubbedObj, 0)
	if wErr != nil {
		return AuditReport{}, fmt.Errorf("WrapUntrustedEvidence: %w", wErr)
	}
	scrubbedPrompt, _ := scrubber.ScrubText(wrapped)
	results = append(results, checkNoCanaries("llm_prompt_payload", scrubbedPrompt, canaries))

	// Surface 5: OpenTelemetry OTLP HTTP JSON & JSONL Span Export Scrubbing
	var otlpBody bytes.Buffer
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = otlpBody.ReadFrom(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	tmpTrace := filepath.Join(tmpDir, "spans.jsonl")
	tr, trErr := telemetry.NewTracer(telemetry.Options{
		ServiceName:  "assay-sec-audit",
		OTLPEndpoint: otlpSrv.URL,
		TraceOutPath: tmpTrace,
	})
	if trErr != nil {
		return AuditReport{}, fmt.Errorf("NewTracer: %w", trErr)
	}
	_, sp := tr.StartSpan(ctx, "audit.span", map[string]any{
		"password":      canaries[0],
		"api_key":       canaries[5],
		"http.auth_hdr": "Authorization: Bearer " + canaries[3],
	})
	sp.SetAttribute("secret", canaries[1])
	sp.SetAttribute("gh_err", "leaked "+canaries[2]+" and https://x?api_key="+canaries[5])
	sp.SetAttribute("cookie_raw", "Cookie: "+canaries[4])
	sp.SetStatus(telemetry.StatusError, "failed auth Bearer "+canaries[3]+" password="+canaries[0])
	sp.End()
	_ = tr.Shutdown(ctx)

	jsonlBytes, _ := os.ReadFile(tmpTrace)
	combinedTelemetry := otlpBody.String() + "\n" + string(jsonlBytes)
	results = append(results, checkNoCanaries("otel_otlp_and_jsonl_spans", combinedTelemetry, canaries))

	// Surface 6: Cloud WORM Hash-Chained Audit Log Scrubbing
	auditSink := cloud.NewMemoryAuditSink()
	auditor, aErr := cloud.NewAuditLogger(auditSink, true, func() time.Time { return time.Now().UTC() })
	if aErr != nil {
		return AuditReport{}, fmt.Errorf("NewAuditLogger: %w", aErr)
	}
	_, _ = auditor.Record(ctx, cloud.AuditEvent{
		TenantID:  "audit-canary-tenant",
		Actor:     "sec-auditor",
		ActorRole: cloud.RoleAdmin,
		Action:    "CANARY_CHECK",
		Outcome:   "ALLOWED",
		Metadata: map[string]any{
			"password": canaries[0],
			"secret":   canaries[1],
			"note":     "Bearer " + canaries[3] + " " + canaries[2] + " ?api_key=" + canaries[5],
			"cookie":   canaries[4],
		},
	})
	auditEntries, _ := auditSink.ListAll(ctx)
	auditJSON, _ := json.Marshal(auditEntries)
	results = append(results, checkNoCanaries("cloud_worm_audit_log", string(auditJSON), canaries))

	rep := AuditReport{
		NFR007Passed:  true,
		TotalSurfaces: len(results),
		Surfaces:      results,
	}
	for _, r := range results {
		rep.TotalCanaries += r.CanariesTested
		rep.LeaksFound += r.LeaksFound
		if !r.Passed || r.LeaksFound > 0 {
			rep.NFR007Passed = false
		}
	}
	return rep, nil
}

func checkNoCanaries(surface, haystack string, canaries []string) SurfaceAuditResult {
	var leaked []string
	for _, c := range canaries {
		if strings.Contains(haystack, c) {
			leaked = append(leaked, c)
		}
	}
	return SurfaceAuditResult{
		Surface:        surface,
		Passed:         len(leaked) == 0,
		CanariesTested: len(canaries),
		LeaksFound:     len(leaked),
		LeakedTokens:   leaked,
	}
}
