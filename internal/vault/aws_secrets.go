package vault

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
	"strings"
	"time"
)

// AWSSecretsManagerConfig configures the AWS Secrets Manager SigV4 adapter (SRS-028).
type AWSSecretsManagerConfig struct {
	Region          string
	Endpoint        string // Optional VPC interface endpoint URL
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	HTTPClient      *http.Client
	NowFn           func() time.Time
}

// AWSSecretsManagerProvider resolves `aws-sm://` secrets using pure-Go SigV4 requests.
type AWSSecretsManagerProvider struct {
	cfg AWSSecretsManagerConfig
}

// NewAWSSecretsManagerProvider constructs an AWS Secrets Manager adapter reading AWS env fallbacks when omitted.
func NewAWSSecretsManagerProvider(cfg AWSSecretsManagerConfig) *AWSSecretsManagerProvider {
	if strings.TrimSpace(cfg.Region) == "" {
		cfg.Region = firstNonEmptyStr(os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"), "us-east-1")
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" {
		cfg.AccessKeyID = strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
	}
	if strings.TrimSpace(cfg.SecretAccessKey) == "" {
		cfg.SecretAccessKey = strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
	}
	if strings.TrimSpace(cfg.SessionToken) == "" {
		cfg.SessionToken = strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN"))
	}
	if strings.TrimSpace(cfg.Endpoint) == "" {
		cfg.Endpoint = fmt.Sprintf("https://secretsmanager.%s.amazonaws.com", cfg.Region)
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.NowFn == nil {
		cfg.NowFn = func() time.Time { return time.Now().UTC() }
	}
	return &AWSSecretsManagerProvider{cfg: cfg}
}

// Name returns "aws-secrets-manager".
func (p *AWSSecretsManagerProvider) Name() string {
	return "aws-secrets-manager"
}

// ReadCredential invokes GetSecretValue with AWS SigV4 signing and returns RAM-only credential fields.
func (p *AWSSecretsManagerProvider) ReadCredential(ctx context.Context, params CredentialReadParams) (CredentialReadResult, error) {
	if strings.TrimSpace(p.cfg.AccessKeyID) == "" || strings.TrimSpace(p.cfg.SecretAccessKey) == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: "AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are required"}
	}
	secretID, field := parseAWSSecretRef(params.SecretRef, params.Field)
	if secretID == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeBadProtocol, Message: "secretRef is required"}
	}

	payloadBytes, _ := json.Marshal(map[string]string{"SecretId": secretID})
	targetURL, err := url.Parse(strings.TrimRight(p.cfg.Endpoint, "/") + "/")
	if err != nil {
		return CredentialReadResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL.String(), bytes.NewReader(payloadBytes))
	if err != nil {
		return CredentialReadResult{}, err
	}

	now := p.cfg.NowFn().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := sha256HexBytes(payloadBytes)

	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "secretsmanager.GetSecretValue")
	req.Header.Set("X-Amz-Date", amzDate)
	if p.cfg.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", p.cfg.SessionToken)
	}

	canonicalHeaders := fmt.Sprintf("content-type:application/x-amz-json-1.1\nhost:%s\nx-amz-date:%s\nx-amz-target:secretsmanager.GetSecretValue\n",
		targetURL.Host, amzDate)
	signedHeaders := "content-type;host;x-amz-date;x-amz-target"
	canonicalRequest := strings.Join([]string{
		http.MethodPost,
		"/",
		"",
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/secretsmanager/aws4_request", dateStamp, p.cfg.Region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256HexBytes([]byte(canonicalRequest)),
	}, "\n")
	sigKey := sigV4Key(p.cfg.SecretAccessKey, dateStamp, p.cfg.Region, "secretsmanager")
	sig := hex.EncodeToString(hmacSHA256Bytes(sigKey, []byte(stringToSign)))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		p.cfg.AccessKeyID, scope, signedHeaders, sig))

	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: err.Error()}
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	defer ZeroBytes(rawResp)

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest && strings.Contains(string(rawResp), "ResourceNotFoundException") {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeSecretNotFound, Message: fmt.Sprintf("AWS secret %q not found", secretID)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: fmt.Sprintf("secretsmanager HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))}
	}

	var smResp struct {
		SecretString string `json:"SecretString"`
		VersionID    string `json:"VersionId"`
	}
	if err := json.Unmarshal(rawResp, &smResp); err != nil {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeBadProtocol, Message: "decode AWS Secrets Manager response: " + err.Error()}
	}

	fields := map[string]string{}
	var jsonFields map[string]any
	if err := json.Unmarshal([]byte(smResp.SecretString), &jsonFields); err == nil && jsonFields != nil {
		for k, v := range jsonFields {
			fields[k] = fmt.Sprint(v)
		}
		username := firstFieldValue(fields, "username", "user", "email")
		sec := ""
		if field != "" {
			sec = fields[field]
		} else {
			sec = firstFieldValue(fields, "password", "secret", "token", "apiKey", "value")
		}
		return CredentialReadResult{
			Username: username,
			Secret:   sec,
			Fields:   fields,
			Provider: p.Name(),
			Version:  smResp.VersionID,
		}, nil
	}

	return CredentialReadResult{
		Secret:   smResp.SecretString,
		Provider: p.Name(),
		Version:  smResp.VersionID,
	}, nil
}

func parseAWSSecretRef(ref, explicitField string) (secretID, field string) {
	clean := strings.TrimSpace(ref)
	clean = strings.TrimPrefix(clean, "aws-sm://")
	if idx := strings.IndexByte(clean, '#'); idx >= 0 {
		field = strings.TrimSpace(clean[idx+1:])
		clean = clean[:idx]
	}
	if strings.TrimSpace(explicitField) != "" {
		field = strings.TrimSpace(explicitField)
	}
	return strings.Trim(clean, "/"), field
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256Bytes(key, msg []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil)
}

func sigV4Key(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256Bytes([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256Bytes(kDate, []byte(region))
	kService := hmacSHA256Bytes(kRegion, []byte(service))
	return hmacSHA256Bytes(kService, []byte("aws4_request"))
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
