package evidence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/assay-qa/assay/internal/driver"
)

var (
	sensitiveHeaders = map[string]bool{
		"authorization":       true,
		"proxy-authorization": true,
		"cookie":              true,
		"set-cookie":          true,
		"x-api-key":           true,
		"x-auth-token":        true,
		"x-csrf-token":        true,
	}

	sensitiveQueryKeys = map[string]bool{
		"token":         true,
		"access_token":  true,
		"id_token":      true,
		"refresh_token": true,
		"csrf":          true,
		"xsrf":          true,
		"auth":          true,
		"apikey":        true,
		"api_key":       true,
		"signature":     true,
		"sig":           true,
		"password":      true,
		"secret":        true,
	}

	sensitiveSegmentTokens = map[string]bool{
		"pass":          true,
		"password":      true,
		"passwd":        true,
		"pin":           true,
		"secret":        true,
		"token":         true,
		"otp":           true,
		"cvv":           true,
		"auth":          true,
		"authorization": true,
		"cookie":        true,
		"csrf":          true,
		"xsrf":          true,
		"signature":     true,
		"sig":           true,
	}

	reQuerySecret = regexp.MustCompile(`(?i)([?&](?:token|access_token|id_token|refresh_token|csrf|xsrf|auth|apikey|api_key|signature|sig|password|secret)=)([^&"'\s<>\\]+)`)
	reKVSecret    = regexp.MustCompile(`(?i)(\b(?:password|passwd|secret|apikey|api_key)\s*[=:]\s*)([^\s&"'<>\\;,]+)`)
	reHeaderText  = regexp.MustCompile(`(?i)(["']?(?:x-api-key|authorization|x-auth-token|x-csrf-token|cookie|set-cookie|password|passwd|secret)["']?\s*:\s*["']?)([^"'\n\r,}]+)(["']?)`)
	reTokenText   = regexp.MustCompile(`\b(?:sk_live_[A-Za-z0-9_]+|gh[opusr]_[A-Za-z0-9_]+|Bearer\s+[A-Za-z0-9._\-]+)\b`)
)

// DefaultScrubber implements ADR-006 HAR/log scrubbing and pure-Go PNG secret-box masking.
type DefaultScrubber struct{}

// NewScrubber returns a DefaultScrubber.
func NewScrubber() *DefaultScrubber {
	return &DefaultScrubber{}
}

// IsSensitiveHeader reports whether an HTTP header name must be redacted.
func IsSensitiveHeader(name string) bool {
	return sensitiveHeaders[strings.ToLower(strings.TrimSpace(name))]
}

// IsSensitiveQueryKey reports whether a URL query parameter carries credentials.
func IsSensitiveQueryKey(name string) bool {
	return sensitiveQueryKeys[strings.ToLower(strings.TrimSpace(name))]
}

// IsSensitiveFieldKey detects credential JSON/form keys using boundary-aware tokenization
// so benign words like "passed" or "pageToken" are never corrupted.
func IsSensitiveFieldKey(key string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if lower == "pagetoken" || lower == "nextpagetoken" {
		return false
	}
	for _, sub := range []string{"password", "passwd", "secret", "otp", "cvv", "apikey", "api_key", "card_number", "card_num", "card_no", "card_pan", "cardnumber", "cardpan"} {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	tokens := splitIdentifierTokens(trimmed)
	for _, tok := range tokens {
		if sensitiveSegmentTokens[tok] {
			return true
		}
	}
	return false
}

func splitIdentifierTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		if r == '_' || r == '-' || r == '.' || r == ' ' || r == '/' {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(runes[i-1]) {
			flush()
		}
		cur.WriteRune(r)
	}
	flush()
	return tokens
}

// ScrubURL redacts sensitive query and fragment parameters while preserving benign params.
func (s *DefaultScrubber) ScrubURL(rawURL string) (string, int) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return s.ScrubText(rawURL)
	}
	count := 0
	if u.RawQuery != "" {
		newQ, c := scrubQueryString(u.RawQuery)
		u.RawQuery = newQ
		count += c
	}
	if u.Fragment != "" && strings.Contains(u.Fragment, "=") {
		newF, c := scrubQueryString(u.Fragment)
		u.Fragment = newF
		count += c
	}
	return u.String(), count
}

func scrubQueryString(raw string) (string, int) {
	parts := strings.Split(raw, "&")
	count := 0
	for i, part := range parts {
		if part == "" {
			continue
		}
		k, _, hasEq := strings.Cut(part, "=")
		decodedKey, err := url.QueryUnescape(k)
		if err != nil {
			decodedKey = k
		}
		if hasEq && IsSensitiveQueryKey(decodedKey) {
			parts[i] = k + "=" + RedactedPlaceholder
			count++
		}
	}
	return strings.Join(parts, "&"), count
}

// ScrubText redacts embedded URL query credentials, header strings, and bearer/API tokens from text/HTML/JS.
func (s *DefaultScrubber) ScrubText(text string) (string, int) {
	total := 0
	out := reQuerySecret.ReplaceAllStringFunc(text, func(match string) string {
		idx := strings.IndexByte(match, '=')
		if idx < 0 {
			return match
		}
		total++
		return match[:idx+1] + RedactedPlaceholder
	})
	out = reKVSecret.ReplaceAllStringFunc(out, func(match string) string {
		sub := reKVSecret.FindStringSubmatch(match)
		if len(sub) != 3 {
			return match
		}
		total++
		return sub[1] + RedactedPlaceholder
	})
	out = reHeaderText.ReplaceAllStringFunc(out, func(match string) string {
		sub := reHeaderText.FindStringSubmatch(match)
		if len(sub) != 4 {
			return match
		}
		total++
		return sub[1] + RedactedPlaceholder + sub[3]
	})
	out = reTokenText.ReplaceAllStringFunc(out, func(_ string) string {
		total++
		return RedactedPlaceholder
	})
	return out, total
}

// ScrubJSONValue recursively redacts sensitive keys and secret-bearing string values.
func (s *DefaultScrubber) ScrubJSONValue(v any) (any, int) {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		count := 0
		for k, item := range val {
			if IsSensitiveFieldKey(k) {
				switch item.(type) {
				case map[string]any, []any:
					sub, c := s.ScrubJSONValue(item)
					out[k] = sub
					count += c
				default:
					out[k] = RedactedPlaceholder
					count++
				}
				continue
			}
			sub, c := s.ScrubJSONValue(item)
			out[k] = sub
			count += c
		}
		return out, count
	case []any:
		out := make([]any, len(val))
		count := 0
		for i, item := range val {
			sub, c := s.ScrubJSONValue(item)
			out[i] = sub
			count += c
		}
		return out, count
	case string:
		return s.ScrubText(val)
	default:
		return v, 0
	}
}

// ScrubConsoleMessages redacts credentials from captured browser console entries.
func (s *DefaultScrubber) ScrubConsoleMessages(msgs []driver.ConsoleMessage) ([]driver.ConsoleMessage, int) {
	out := make([]driver.ConsoleMessage, len(msgs))
	count := 0
	for i, m := range msgs {
		scrubbed, c := s.ScrubText(m.Text)
		m.Text = scrubbed
		out[i] = m
		count += c
	}
	return out, count
}

// ScrubPageErrors redacts credentials from uncaught page error messages and stacks.
func (s *DefaultScrubber) ScrubPageErrors(errs []driver.PageError) ([]driver.PageError, int) {
	out := make([]driver.PageError, len(errs))
	count := 0
	for i, e := range errs {
		msg, c1 := s.ScrubText(e.Message)
		stack, c2 := s.ScrubText(e.Stack)
		e.Message = msg
		e.Stack = stack
		out[i] = e
		count += c1 + c2
	}
	return out, count
}

// ScrubHAR strips sensitive headers, cookies, query params, POST bodies, and response text from a HAR file.
// Fails closed with ASY-SEC-REDACT if the input cannot be read or parsed as a HAR document.
func (s *DefaultScrubber) ScrubHAR(ctx context.Context, inPath, outPath string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("%s: %w", ErrCodeRedaction, err)
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return 0, fmt.Errorf("%s: read HAR %s: %w", ErrCodeRedaction, inPath, err)
	}

	var har map[string]any
	if err := json.Unmarshal(raw, &har); err != nil {
		return 0, fmt.Errorf("%s: invalid HAR JSON %s: %w", ErrCodeRedaction, inPath, err)
	}
	logObj, ok := har["log"].(map[string]any)
	if !ok {
		return 0, fmt.Errorf("%s: HAR missing top-level log object", ErrCodeRedaction)
	}

	scrubCount := 0
	entries, _ := logObj["entries"].([]any)
	for _, rawEntry := range entries {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		for _, side := range []string{"request", "response"} {
			part, ok := entry[side].(map[string]any)
			if !ok {
				continue
			}
			scrubCount += s.scrubHARHeaders(part)
			scrubCount += s.scrubHARCookies(part)
		}
		if req, ok := entry["request"].(map[string]any); ok {
			scrubCount += s.scrubHARRequest(req)
		}
		if resp, ok := entry["response"].(map[string]any); ok {
			scrubCount += s.scrubHARResponse(resp)
		}
	}

	var outBuf bytes.Buffer
	enc := json.NewEncoder(&outBuf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(har); err != nil {
		return 0, fmt.Errorf("%s: marshal scrubbed HAR: %w", ErrCodeRedaction, err)
	}
	if err := writeFileAtomic(outPath, outBuf.Bytes(), 0o600); err != nil {
		return 0, fmt.Errorf("%s: write scrubbed HAR %s: %w", ErrCodeRedaction, outPath, err)
	}
	return scrubCount, nil
}

func (s *DefaultScrubber) scrubHARHeaders(part map[string]any) int {
	headers, _ := part["headers"].([]any)
	count := 0
	for _, rawHdr := range headers {
		hdr, ok := rawHdr.(map[string]any)
		if !ok {
			continue
		}
		name, _ := hdr["name"].(string)
		if IsSensitiveHeader(name) {
			hdr["value"] = RedactedPlaceholder
			count++
			continue
		}
		if strings.EqualFold(strings.TrimSpace(name), "referer") {
			if val, ok := hdr["value"].(string); ok && strings.Contains(val, "?") {
				scrubbed, c := s.ScrubURL(val)
				hdr["value"] = scrubbed
				count += c
			}
		}
	}
	return count
}

func (s *DefaultScrubber) scrubHARCookies(part map[string]any) int {
	cookies, _ := part["cookies"].([]any)
	count := 0
	for _, rawCk := range cookies {
		ck, ok := rawCk.(map[string]any)
		if !ok {
			continue
		}
		if _, exists := ck["value"]; exists {
			ck["value"] = RedactedPlaceholder
			count++
		}
	}
	return count
}

func (s *DefaultScrubber) scrubHARRequest(req map[string]any) int {
	count := 0
	if rawURL, ok := req["url"].(string); ok && rawURL != "" {
		scrubbed, c := s.ScrubURL(rawURL)
		req["url"] = scrubbed
		count += c
	}
	if qParams, ok := req["queryString"].([]any); ok {
		for _, rawQP := range qParams {
			qp, ok := rawQP.(map[string]any)
			if !ok {
				continue
			}
			if name, _ := qp["name"].(string); IsSensitiveQueryKey(name) {
				qp["value"] = RedactedPlaceholder
				count++
			}
		}
	}
	if postData, ok := req["postData"].(map[string]any); ok {
		if params, ok := postData["params"].([]any); ok {
			for _, rawParam := range params {
				p, ok := rawParam.(map[string]any)
				if !ok {
					continue
				}
				if name, _ := p["name"].(string); IsSensitiveFieldKey(name) {
					p["value"] = RedactedPlaceholder
					count++
				}
			}
		}
		if rawText, ok := postData["text"].(string); ok && strings.TrimSpace(rawText) != "" {
			scrubbed, c := s.scrubStructuredOrText(rawText)
			postData["text"] = scrubbed
			count += c
		}
	}
	return count
}

func (s *DefaultScrubber) scrubHARResponse(resp map[string]any) int {
	content, ok := resp["content"].(map[string]any)
	if !ok {
		return 0
	}
	rawText, ok := content["text"].(string)
	if !ok || strings.TrimSpace(rawText) == "" {
		return 0
	}
	scrubbed, c := s.scrubStructuredOrText(rawText)
	content["text"] = scrubbed
	return c
}

func (s *DefaultScrubber) scrubStructuredOrText(raw string) (string, int) {
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		scrubbedObj, c := s.ScrubJSONValue(parsed)
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if mErr := enc.Encode(scrubbedObj); mErr == nil {
			return strings.TrimRight(buf.String(), "\n"), c
		}
	}
	return s.ScrubText(raw)
}

// MaskScreenshot paints opaque black rectangles over every secret bounding box using Go stdlib PNG
// and verifies readback pixels before returning (ADR-006).
func (s *DefaultScrubber) MaskScreenshot(ctx context.Context, inPath, outPath string, boxes []SecretBox) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("%s: %w", ErrCodeRedaction, err)
	}
	inFile, err := os.Open(inPath)
	if err != nil {
		return 0, fmt.Errorf("%s: open screenshot %s: %w", ErrCodeRedaction, inPath, err)
	}
	srcImg, err := png.Decode(inFile)
	_ = inFile.Close()
	if err != nil {
		return 0, fmt.Errorf("%s: decode screenshot %s: %w", ErrCodeRedaction, inPath, err)
	}

	bounds := srcImg.Bounds()
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, bounds, srcImg, bounds.Min, draw.Src)

	black := image.NewUniform(color.RGBA{R: 0, G: 0, B: 0, A: 255})
	clamped := make([]image.Rectangle, 0, len(boxes))
	for _, b := range boxes {
		if b.Width <= 0 || b.Height <= 0 {
			continue
		}
		rect := image.Rect(b.X, b.Y, b.X+b.Width, b.Y+b.Height).Intersect(bounds)
		if rect.Empty() {
			continue
		}
		draw.Draw(canvas, rect, black, image.Point{}, draw.Src)
		clamped = append(clamped, rect)
	}

	if err := writePNGAtomic(outPath, canvas); err != nil {
		return 0, fmt.Errorf("%s: write masked screenshot %s: %w", ErrCodeRedaction, outPath, err)
	}

	if err := verifyMaskedPixels(outPath, clamped); err != nil {
		_ = os.Remove(outPath)
		return 0, err
	}
	return len(clamped), nil
}

func writePNGAtomic(path string, img image.Image) error {
	var buf []byte
	pw := &byteBufferWriter{buf: &buf}
	if err := png.Encode(pw, img); err != nil {
		return err
	}
	return writeFileAtomic(path, buf, 0o600)
}

type byteBufferWriter struct {
	buf *[]byte
}

func (w *byteBufferWriter) Write(p []byte) (int, error) {
	*w.buf = append(*w.buf, p...)
	return len(p), nil
}

func verifyMaskedPixels(path string, rects []image.Rectangle) error {
	if len(rects) == 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("%s: verify masked screenshot %s: %w", ErrCodeRedaction, path, err)
	}
	decoded, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("%s: re-decode masked screenshot %s: %w", ErrCodeRedaction, path, err)
	}
	for _, rect := range rects {
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b, a := decoded.At(x, y).RGBA()
				if r != 0 || g != 0 || b != 0 || a != 0xffff {
					return fmt.Errorf("%s: masked pixel verification failed at (%d,%d)", ErrCodeRedaction, x, y)
				}
			}
		}
	}
	return nil
}
