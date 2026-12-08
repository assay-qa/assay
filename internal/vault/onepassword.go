package vault

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// OnePasswordConfig configures the 1Password Connect REST API adapter (SRS-028).
type OnePasswordConfig struct {
	ConnectHost string
	Token       string
	HTTPClient  *http.Client
}

// OnePasswordProvider resolves `op://<vault>/<item>[/<field>]` secrets via 1Password Connect into RAM.
type OnePasswordProvider struct {
	cfg OnePasswordConfig
}

// NewOnePasswordProvider creates a 1Password Connect adapter reading OP_CONNECT_HOST/OP_CONNECT_TOKEN env fallbacks.
func NewOnePasswordProvider(cfg OnePasswordConfig) *OnePasswordProvider {
	if strings.TrimSpace(cfg.ConnectHost) == "" {
		cfg.ConnectHost = strings.TrimSpace(os.Getenv("OP_CONNECT_HOST"))
	}
	if strings.TrimSpace(cfg.Token) == "" {
		cfg.Token = strings.TrimSpace(os.Getenv("OP_CONNECT_TOKEN"))
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &OnePasswordProvider{cfg: cfg}
}

// Name returns "1password".
func (p *OnePasswordProvider) Name() string {
	return "1password"
}

// ReadCredential fetches a 1Password item cleanly into RAM without writing temporary files.
func (p *OnePasswordProvider) ReadCredential(ctx context.Context, params CredentialReadParams) (CredentialReadResult, error) {
	if strings.TrimSpace(p.cfg.ConnectHost) == "" || strings.TrimSpace(p.cfg.Token) == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: "OP_CONNECT_HOST and OP_CONNECT_TOKEN are required"}
	}
	vaultID, itemID, fieldOverride := parseOnePasswordRef(params.SecretRef, params.Field)
	if vaultID == "" || itemID == "" {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeBadProtocol, Message: "secretRef must use op://<vaultId>/<itemId>[#field]"}
	}

	endpoint := fmt.Sprintf("%s/v1/vaults/%s/items/%s", strings.TrimRight(p.cfg.ConnectHost, "/"), vaultID, itemID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CredentialReadResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.Token)

	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	defer ZeroBytes(body)

	if resp.StatusCode == http.StatusNotFound {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeSecretNotFound, Message: fmt.Sprintf("1Password item %s/%s not found", vaultID, itemID)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeVaultUnavailable, Message: fmt.Sprintf("1Password HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))}
	}

	var item struct {
		Version int `json:"version"`
		Fields  []struct {
			ID      string `json:"id"`
			Label   string `json:"label"`
			Purpose string `json:"purpose"`
			Value   string `json:"value"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(body, &item); err != nil {
		return CredentialReadResult{}, &PluginError{Code: ErrCodeBadProtocol, Message: "decode 1Password response: " + err.Error()}
	}

	fields := make(map[string]string, len(item.Fields))
	var username, secretVal string
	for _, f := range item.Fields {
		key := firstNonEmptyStr(f.Label, f.ID, f.Purpose)
		if key != "" {
			fields[strings.ToLower(key)] = f.Value
		}
		if strings.EqualFold(f.Purpose, "USERNAME") || strings.EqualFold(f.Label, "username") {
			username = f.Value
		}
		if strings.EqualFold(f.Purpose, "PASSWORD") || strings.EqualFold(f.Label, "password") {
			secretVal = f.Value
		}
	}
	if fieldOverride != "" {
		if v, ok := fields[strings.ToLower(fieldOverride)]; ok {
			secretVal = v
		}
	}
	ver := ""
	if item.Version > 0 {
		ver = fmt.Sprintf("%d", item.Version)
	}
	return CredentialReadResult{
		Username: username,
		Secret:   secretVal,
		Fields:   fields,
		Provider: p.Name(),
		Version:  ver,
	}, nil
}

func parseOnePasswordRef(ref, explicitField string) (vaultID, itemID, field string) {
	clean := strings.TrimSpace(ref)
	clean = strings.TrimPrefix(clean, "op://")
	if idx := strings.IndexByte(clean, '#'); idx >= 0 {
		field = strings.TrimSpace(clean[idx+1:])
		clean = clean[:idx]
	}
	parts := strings.Split(strings.Trim(clean, "/"), "/")
	if len(parts) >= 2 {
		vaultID = parts[0]
		itemID = parts[1]
	}
	if len(parts) >= 3 && field == "" {
		field = parts[2]
	}
	if strings.TrimSpace(explicitField) != "" {
		field = strings.TrimSpace(explicitField)
	}
	return vaultID, itemID, field
}
