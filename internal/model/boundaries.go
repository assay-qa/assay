package model

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var (
	reThinkBlock = regexp.MustCompile(`(?is)<think>.*?</think>`)
	reJSONFence  = regexp.MustCompile("(?is)^```(?:json)?\\s*(.*?)\\s*```$")
)

// WrapUntrustedEvidence serializes untrusted DOM/AX/HAR evidence, caps length to maxChars,
// and wraps it in a per-call CSPRNG nonce boundary (ADR-009).
func WrapUntrustedEvidence(origin string, payload any, maxChars int) (string, string, error) {
	if maxChars <= 0 {
		maxChars = DefaultMaxOutputChars
	}
	if strings.TrimSpace(origin) == "" {
		origin = "unknown"
	}

	var rawBytes [8]byte
	if _, err := rand.Read(rawBytes[:]); err != nil {
		return "", "", fmt.Errorf("generate ADR-009 nonce: %w", err)
	}
	nonce := hex.EncodeToString(rawBytes[:])

	var serialized string
	switch v := payload.(type) {
	case string:
		serialized = v
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(v); err != nil {
			return "", "", fmt.Errorf("serialize untrusted evidence: %w", err)
		}
		serialized = strings.TrimRight(buf.String(), "\n")
	}

	serialized = truncateRunes(serialized, maxChars)
	wrapped := fmt.Sprintf(
		"--- AGENT_BROWSER_PAGE_CONTENT nonce=%s origin=%s ---\n%s\n--- END_AGENT_BROWSER_PAGE_CONTENT nonce=%s ---",
		nonce, origin, serialized, nonce,
	)
	return nonce, wrapped, nil
}

// StripThinkingAndFences removes residual <think>...</think> tags and ```json markdown fences.
func StripThinkingAndFences(raw string) string {
	cleaned := strings.TrimSpace(reThinkBlock.ReplaceAllString(raw, ""))
	if m := reJSONFence.FindStringSubmatch(cleaned); len(m) == 2 {
		cleaned = strings.TrimSpace(m[1])
	}
	return cleaned
}

func truncateRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxChars {
			return s[:idx] + "\n...[truncated]"
		}
		count++
	}
	return s
}
