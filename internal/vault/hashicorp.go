package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// HashiCorpVaultConfig configures the out-of-process HashiCorp Vault KV v2 adapter (SRS-028).
type HashiCorpVaultConfig struct {
	Address    string
	Token      string
	Namespace  string
	Mount      string
	HTTPClient *http.Client
}

// HashiCorpVaultProvider reads KV v2 secrets over HTTPS/HTTP into RAM without disk persistence.
type HashiCorpVaultProvider struct {
	cfg HashiCorpVaultConfig
}

// NewHashiCorpVaultProvider creates a HashiCorpVaultProvider reading VAULT_ADDR/VAULT_TOKEN fallbacks when omitted.
func NewHashiCorpVaultProvider(cfg HashiCorpVaultConfig) *HashiCorpVaultProvider {
	if strings.TrimSpace(cfg.Address) == "" {
		cfg.Address = strings.TrimSpace(os.Getenv("VAULT_ADDR"))
	}
	if strings.TrimSpace(cfg.Token) == "" {
		cfg.Token = strings.TrimSpace(os.Getenv("VAULT_TOKEN"))
	}
	if strings.TrimSpace(cfg.Namespace) == "" {
		cfg.Namespace = strings.TrimSpace(os.Getenv("VAULT_NAMESPACE"))
	}
	if strings.TrimSpace(cfg.Mount) == "" {
		cfg.Mount = "secret"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &HashiCorpVaultProvider{cfg: cfg}
}

// Name returns "hashicorp-vault".
func (p *HashiCorpVaultProvider) Name() string {
	return "hashicorp-vault"
}

// ReadCredential resolves a vault://<path> (or plain <path>) KV v2 secret directly into RAM.
func (p *HashiCorpVaultProvider) ReadCredential(ctx context.Context, params CredentialReadParams) (CredentialReadResult, error) {
	if strings.TrimSpace(p.cfg.Address) == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: "VAULT_ADDR is required"}
	}
	if strings.TrimSpace(p.cfg.Token) == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: "VAULT_TOKEN is required"}
	}
	mount, secretPath, fieldOverride := parseHashiCorpRef(p.cfg.Mount, params.SecretRef, params.Field)
	if secretPath == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeBadProtocol, Message: "secretRef path is required"}
	}

	endpoint := fmt.Sprintf("%s/v1/%s/data/%s", strings.TrimRight(p.cfg.Address, "/"), strings.Trim(mount, "/"), strings.TrimLeft(secretPath, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CredentialReadResult{}, err
	}
	req.Header.Set("X-Vault-Token", p.cfg.Token)
	if p.cfg.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", p.cfg.Namespace)
	}

	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	defer ZeroBytes(body)

	if resp.StatusCode == http.StatusNotFound {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeSecretNotFound, Message: fmt.Sprintf("vault secret %q not found", secretPath)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: fmt.Sprintf("vault HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))}
	}

	var parsed struct {
		LeaseDuration int `json:"lease_duration"`
		Data          struct {
			Data     map[string]any `json:"data"`
			Metadata struct {
				Version int `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeBadProtocol, Message: "decode Vault KV v2 response: " + err.Error()}
	}

	fields := make(map[string]string, len(parsed.Data.Data))
	for k, v := range parsed.Data.Data {
		fields[k] = fmt.Sprint(v)
	}
	username := firstFieldValue(fields, "username", "user", "email")
	secretVal := ""
	if fieldOverride != "" {
		secretVal = fields[fieldOverride]
	} else {
		secretVal = firstFieldValue(fields, "password", "secret", "token", "apiKey", "value")
	}
	if secretVal == "" && username == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeSecretNotFound, Message: "secret contains no matching credential field"}
	}

	ver := ""
	if parsed.Data.Metadata.Version > 0 {
		ver = strconv.Itoa(parsed.Data.Metadata.Version)
	}
	return CredentialReadResult{
		Username:   username,
		Secret:     secretVal,
		Fields:     fields,
		Provider:   p.Name(),
		Version:    ver,
		TTLSeconds: parsed.LeaseDuration,
	}, nil
}

func parseHashiCorpRef(defaultMount, ref, explicitField string) (mount, path, field string) {
	mount = defaultMount
	clean := strings.TrimSpace(ref)
	clean = strings.TrimPrefix(clean, "vault://")
	if idx := strings.IndexByte(clean, '#'); idx >= 0 {
		field = strings.TrimSpace(clean[idx+1:])
		clean = clean[:idx]
	}
	if strings.TrimSpace(explicitField) != "" {
		field = strings.TrimSpace(explicitField)
	}
	clean = strings.Trim(clean, "/")
	if strings.HasPrefix(clean, "secret/") {
		mount = "secret"
		clean = strings.TrimPrefix(clean, "secret/")
	} else if strings.HasPrefix(clean, "kv/") {
		mount = "kv"
		clean = strings.TrimPrefix(clean, "kv/")
	}
	return mount, clean, field
}

func firstFieldValue(fields map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := fields[k]; v != "" {
			return v
		}
	}
	return ""
}
