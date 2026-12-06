package model

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

const (
	defaultBedrockRegion = "us-east-1"
	defaultBedrockModel  = "us.anthropic.claude-sonnet-4-20250514-v1:0"
)

// BedrockProvider targets the AWS Bedrock Runtime Converse API (`/model/{modelId}/converse`),
// authenticating via either `AWS_BEARER_TOKEN_BEDROCK` (or APIKeyEnv) or AWS SigV4 (`AWS_ACCESS_KEY_ID` + `AWS_SECRET_ACCESS_KEY`).
type BedrockProvider struct {
	Model           string
	Region          string
	BaseURL         string
	APIKey          string
	APIKeyEnv       string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	HTTPClient      *http.Client
	Retry           RetryOptions
	NowFunc         func() time.Time
}

// Name returns "bedrock".
func (p *BedrockProvider) Name() string { return "bedrock" }

func (p *BedrockProvider) resolveRegion() string {
	for _, candidate := range []string{
		p.Region,
		os.Getenv("AWS_REGION"),
		os.Getenv("AWS_DEFAULT_REGION"),
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return defaultBedrockRegion
}

func (p *BedrockProvider) resolveBearerToken() string {
	if tok := strings.TrimSpace(p.APIKey); tok != "" {
		return tok
	}
	if envName := strings.TrimSpace(p.APIKeyEnv); envName != "" {
		return strings.TrimSpace(os.Getenv(envName))
	}
	return strings.TrimSpace(os.Getenv("AWS_BEARER_TOKEN_BEDROCK"))
}

func (p *BedrockProvider) resolveSigV4Creds() (accessKey, secretKey, sessionToken string) {
	accessKey = strings.TrimSpace(p.AccessKeyID)
	if accessKey == "" {
		accessKey = strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
	}
	secretKey = strings.TrimSpace(p.SecretAccessKey)
	if secretKey == "" {
		secretKey = strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
	}
	sessionToken = strings.TrimSpace(p.SessionToken)
	if sessionToken == "" {
		sessionToken = strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN"))
	}
	return accessKey, secretKey, sessionToken
}

// CompleteJSON invokes AWS Bedrock Runtime Converse API with strict JSON role prompts and multimodal support.
func (p *BedrockProvider) CompleteJSON(ctx context.Context, req RoleRequest) (ProviderResponse, error) {
	region := p.resolveRegion()
	bearer := p.resolveBearerToken()
	accessKey, secretKey, sessionToken := p.resolveSigV4Creds()
	if bearer == "" && (accessKey == "" || secretKey == "") {
		return ProviderResponse{}, &ProviderConfigError{
			Provider: p.Name(),
			Message:  "missing AWS Bedrock credentials (set AWS_BEARER_TOKEN_BEDROCK or AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY)",
		}
	}

	modelID := strings.TrimSpace(p.Model)
	if modelID == "" {
		modelID = defaultBedrockModel
	}
	base := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	if base == "" {
		base = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	endpoint := base + "/model/" + awsPathEscape(modelID) + "/converse"
	parsedURL, err := url.Parse(endpoint)
	if err != nil {
		return ProviderResponse{}, fmt.Errorf("invalid bedrock endpoint %q: %w", endpoint, err)
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = DefaultMaxTokens
	}

	msgs := buildMessages(req)
	var systemBlocks []map[string]any
	converseMsgs := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "system" {
			if strings.TrimSpace(m.Content) != "" {
				systemBlocks = append(systemBlocks, map[string]any{"text": m.Content})
			}
			continue
		}
		mappedRole := "user"
		if m.Role == "assistant" {
			mappedRole = "assistant"
		}
		contentBlocks := make([]map[string]any, 0, 1+len(m.Images)*2)
		if strings.TrimSpace(m.Content) != "" {
			contentBlocks = append(contentBlocks, map[string]any{"text": m.Content})
		}
		for _, img := range m.Images {
			if strings.TrimSpace(img.Label) != "" {
				contentBlocks = append(contentBlocks, map[string]any{
					"text": fmt.Sprintf("[Image: %s]", img.Label),
				})
			}
			contentBlocks = append(contentBlocks, map[string]any{
				"image": map[string]any{
					"format": bedrockImageFormat(img.MediaType),
					"source": map[string]any{
						"bytes": img.Data,
					},
				},
			})
		}
		if len(contentBlocks) == 0 {
			contentBlocks = append(contentBlocks, map[string]any{"text": ""})
		}
		converseMsgs = append(converseMsgs, map[string]any{
			"role":    mappedRole,
			"content": contentBlocks,
		})
	}
	if len(req.JSONSchema) > 0 {
		systemBlocks = append(systemBlocks, map[string]any{
			"text": "Respond with a single valid JSON object matching the required schema and no markdown fences.",
		})
	}

	body := map[string]any{
		"messages": converseMsgs,
		"inferenceConfig": map[string]any{
			"maxTokens":   maxTok,
			"temperature": req.Temperature,
		},
	}
	if len(systemBlocks) > 0 {
		body["system"] = systemBlocks
	}

	rawBody, err := json.Marshal(body)
	if err != nil {
		return ProviderResponse{}, fmt.Errorf("marshal %s request: %w", p.Name(), err)
	}

	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	ro := defaultRetryOptions(p.Retry)
	nowFn := p.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}

	var parsed map[string]any
	var latencyMS float64
	for attempt := 0; attempt <= ro.MaxRetries; attempt++ {
		httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if reqErr != nil {
			return ProviderResponse{}, fmt.Errorf("build %s request: %w", p.Name(), reqErr)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")
		if bearer != "" {
			httpReq.Header.Set("Authorization", "Bearer "+bearer)
		} else {
			signBedrockSigV4(httpReq, parsedURL, rawBody, region, accessKey, secretKey, sessionToken, nowFn().UTC())
		}

		t0 := time.Now()
		resp, doErr := client.Do(httpReq)
		latencyMS = float64(time.Since(t0).Microseconds()) / 1000.0
		if doErr != nil {
			return ProviderResponse{}, doErr
		}
		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return ProviderResponse{}, readErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if err := json.Unmarshal(respBytes, &parsed); err != nil {
				return ProviderResponse{}, fmt.Errorf("decode %s JSON response: %w", p.Name(), err)
			}
			content, tokIn, tokOut := parseBedrockConverseResponse(parsed)
			return ProviderResponse{
				Content:   content,
				TokensIn:  tokIn,
				TokensOut: tokOut,
				LatencyMS: latencyMS,
				Provider:  p.Name(),
				Model:     modelID,
			}, nil
		}

		errBody := string(respBytes)
		if len(errBody) > 500 {
			errBody = errBody[:500]
		}
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && attempt < ro.MaxRetries {
			delay := computeRetryDelay(resp.Header.Get("Retry-After"), attempt, ro)
			if sErr := ro.SleepFunc(ctx, delay); sErr != nil {
				return ProviderResponse{}, sErr
			}
			continue
		}
		return ProviderResponse{}, &HTTPError{
			StatusCode: resp.StatusCode,
			Provider:   p.Name(),
			URL:        endpoint,
			Body:       errBody,
		}
	}

	return ProviderResponse{}, fmt.Errorf("exhausted transient retries for %s (%s)", p.Name(), endpoint)
}

func bedrockImageFormat(mediaType string) string {
	sub := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "image/")
	switch sub {
	case "jpg", "jpeg":
		return "jpeg"
	case "png", "webp", "gif":
		return sub
	default:
		return "png"
	}
}

func parseBedrockConverseResponse(resp map[string]any) (string, int, int) {
	var content strings.Builder
	if outMap, ok := resp["output"].(map[string]any); ok {
		if msgMap, ok := outMap["message"].(map[string]any); ok {
			if blocks, ok := msgMap["content"].([]any); ok {
				for _, rawBlock := range blocks {
					blk, ok := rawBlock.(map[string]any)
					if !ok {
						continue
					}
					if txt, ok := blk["text"].(string); ok {
						content.WriteString(txt)
					}
				}
			}
		}
	}
	usage, _ := resp["usage"].(map[string]any)
	return content.String(), intFromAny(usage["inputTokens"]), intFromAny(usage["outputTokens"])
}

func signBedrockSigV4(
	req *http.Request,
	parsedURL *url.URL,
	payload []byte,
	region, accessKey, secretKey, sessionToken string,
	nowUTC time.Time,
) {
	amzDate := nowUTC.Format("20060102T150405Z")
	dateStamp := nowUTC.Format("20060102")
	payloadHash := sha256Hex(payload)

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	canonicalHeadersMap := map[string]string{
		"host":                 parsedURL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if sessionToken != "" {
		canonicalHeadersMap["x-amz-security-token"] = sessionToken
	}

	headerKeys := make([]string, 0, len(canonicalHeadersMap))
	for k := range canonicalHeadersMap {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)

	var canonHeaders strings.Builder
	for _, k := range headerKeys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.TrimSpace(canonicalHeadersMap[k]))
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerKeys, ";")

	canonURI := parsedURL.EscapedPath()
	if canonURI == "" {
		canonURI = "/"
	} else {
		// AWS SigV4 (non-S3 services) double-encodes path segments, e.g. %3A -> %253A.
		canonURI = strings.ReplaceAll(canonURI, "%", "%25")
	}

	canonReq := strings.Join([]string{
		req.Method,
		canonURI,
		canonicalQueryString(parsedURL.Query()),
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/bedrock/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte("bedrock"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, credentialScope, signedHeaders, signature,
	)
	req.Header.Set("Authorization", authHeader)
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		ek := awsQueryEscape(k)
		for _, v := range vals {
			parts = append(parts, ek+"="+awsQueryEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsPathEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func awsQueryEscape(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, msg []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil)
}
