// Package vault implements out-of-process `agent-browser.plugin.v1` stdio adapters
// (`credential.read` / `plugin.manifest`) for HashiCorp Vault, AWS Secrets Manager, and 1Password
// so credentials remain strictly in RAM during login without touching disk or LLM context (SRS-028, NFR-007).
package vault

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

const (
	// ProtocolVersionV1 is the canonical out-of-process plugin wire protocol (agent-browser Security).
	ProtocolVersionV1 = "agent-browser.plugin.v1"

	// MethodManifest and MethodCredentialRead define supported RPC methods.
	MethodManifest       = "plugin.manifest"
	MethodCredentialRead = "credential.read"

	ErrCodeVaultUnavailable = "ASY-VAULT-UNAVAILABLE"
	ErrCodeSecretNotFound   = "ASY-VAULT-NOT_FOUND"
	ErrCodeBadProtocol      = "ASY-VAULT-PROTOCOL"
)

// PluginRequest represents one newline-delimited JSON RPC frame written to plugin stdin.
type PluginRequest struct {
	Protocol string          `json:"protocol"`
	ID       string          `json:"id"`
	Method   string          `json:"method"`
	Params   json.RawMessage `json:"params,omitempty"`
}

// CredentialReadParams identifies which secret and optional field/tenant to resolve into RAM.
type CredentialReadParams struct {
	SecretRef string `json:"secretRef"`
	Field     string `json:"field,omitempty"`
	TenantID  string `json:"tenantId,omitempty"`
}

// PluginError captures structured failure diagnostics returned over stdout.
type PluginError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *PluginError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// PluginManifest declares out-of-process capabilities and RAM-only storage guarantee.
type PluginManifest struct {
	Protocol      string   `json:"protocol"`
	Name          string   `json:"name"`
	Provider      string   `json:"provider"`
	Capabilities  []string `json:"capabilities"`
	RAMOnly       bool     `json:"ramOnly"`
	NoDiskWrites  bool     `json:"noDiskWrites"`
	ZeroLLMExport bool     `json:"zeroLlmExport"`
}

// CredentialReadResult carries fetched credentials returned by Provider implementations.
type CredentialReadResult struct {
	Username   string            `json:"username,omitempty"`
	Secret     string            `json:"secret,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
	Provider   string            `json:"provider"`
	Version    string            `json:"version,omitempty"`
	TTLSeconds int               `json:"ttlSeconds,omitempty"`
}

// PluginResponse represents one newline-delimited JSON RPC response read from plugin stdout.
type PluginResponse struct {
	Protocol string          `json:"protocol"`
	ID       string          `json:"id"`
	OK       bool            `json:"ok"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *PluginError    `json:"error,omitempty"`
}

// SecretMaterial holds resolved secrets strictly in caller RAM and provides deterministic Wipe() zeroing.
type SecretMaterial struct {
	Username   []byte
	Secret     []byte
	Provider   string
	Version    string
	TTLSeconds int
}

// Wipe overwrites sensitive byte slices in memory with zeroes once login injection completes (SRS §6).
func (m *SecretMaterial) Wipe() {
	if m == nil {
		return
	}
	ZeroBytes(m.Username)
	ZeroBytes(m.Secret)
	m.Username = nil
	m.Secret = nil
}

// ZeroBytes overwrites b in-place with zeroes so plaintext secrets do not linger in RAM buffers.
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// Provider resolves a CredentialReadParams lookup directly from an Enterprise Vault into RAM.
type Provider interface {
	Name() string
	ReadCredential(ctx context.Context, params CredentialReadParams) (CredentialReadResult, error)
}

// ServeStdio executes the out-of-process `agent-browser.plugin.v1` JSON-lines RPC loop until EOF.
// It performs zero disk I/O and returns decrypted credentials strictly over stdout pipes.
func ServeStdio(ctx context.Context, r io.Reader, w io.Writer, provider Provider) error {
	if provider == nil {
		return errors.New("vault provider cannot be nil")
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16<<10), 1<<20)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req PluginRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(PluginResponse{
				Protocol: ProtocolVersionV1,
				ID:       "",
				OK:       false,
				Error:    &PluginError{Code: ErrCodeBadProtocol, Message: "invalid JSON request: " + err.Error()},
			})
			continue
		}
		if strings.TrimSpace(req.Protocol) != ProtocolVersionV1 {
			_ = enc.Encode(PluginResponse{
				Protocol: ProtocolVersionV1,
				ID:       req.ID,
				OK:       false,
				Error:    &PluginError{Code: ErrCodeBadProtocol, Message: fmt.Sprintf("unsupported protocol %q (expected %q)", req.Protocol, ProtocolVersionV1)},
			})
			continue
		}

		switch req.Method {
		case MethodManifest:
			resBytes, _ := json.Marshal(PluginManifest{
				Protocol:      ProtocolVersionV1,
				Name:          "assay-vault-" + provider.Name(),
				Provider:      provider.Name(),
				Capabilities:  []string{MethodManifest, MethodCredentialRead},
				RAMOnly:       true,
				NoDiskWrites:  true,
				ZeroLLMExport: true,
			})
			if err := enc.Encode(PluginResponse{
				Protocol: ProtocolVersionV1,
				ID:       req.ID,
				OK:       true,
				Result:   resBytes,
			}); err != nil {
				return err
			}

		case MethodCredentialRead:
			var params CredentialReadParams
			if len(req.Params) > 0 {
				if err := json.Unmarshal(req.Params, &params); err != nil {
					_ = enc.Encode(PluginResponse{
						Protocol: ProtocolVersionV1,
						ID:       req.ID,
						OK:       false,
						Error:    &PluginError{Code: ErrCodeBadProtocol, Message: "invalid credential.read params: " + err.Error()},
					})
					continue
				}
			}
			res, err := provider.ReadCredential(ctx, params)
			if err != nil {
				code := ErrCodeVaultUnavailable
				var pe *PluginError
				if errors.As(err, &pe) && pe.Code != "" {
					code = pe.Code
				}
				_ = enc.Encode(PluginResponse{
					Protocol: ProtocolVersionV1,
					ID:       req.ID,
					OK:       false,
					Error:    &PluginError{Code: code, Message: err.Error()},
				})
				continue
			}
			if res.Provider == "" {
				res.Provider = provider.Name()
			}
			resBytes, _ := json.Marshal(res)
			err = enc.Encode(PluginResponse{
				Protocol: ProtocolVersionV1,
				ID:       req.ID,
				OK:       true,
				Result:   resBytes,
			})
			ZeroBytes(resBytes)
			if err != nil {
				return err
			}

		default:
			_ = enc.Encode(PluginResponse{
				Protocol: ProtocolVersionV1,
				ID:       req.ID,
				OK:       false,
				Error:    &PluginError{Code: ErrCodeBadProtocol, Message: fmt.Sprintf("unknown method %q", req.Method)},
			})
		}
	}
	return sc.Err()
}

// StdioPluginClient invokes an out-of-process `agent-browser.plugin.v1` subprocess via stdin/stdout pipes.
type StdioPluginClient struct {
	Command string
	Args    []string
	Env     []string
	WorkDir string
	Timeout time.Duration
}

// HandshakeAndReadCredential spawns the out-of-process plugin, verifies `plugin.manifest`, calls `credential.read`,
// and returns RAM-only SecretMaterial while writing zero temporary files to disk.
func (c *StdioPluginClient) HandshakeAndReadCredential(ctx context.Context, params CredentialReadParams) (PluginManifest, *SecretMaterial, error) {
	if strings.TrimSpace(c.Command) == "" {
		return PluginManifest{}, nil, fmt.Errorf("vault plugin command is required")
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, c.Command, c.Args...)
	if len(c.Env) > 0 {
		cmd.Env = append(cmd.Environ(), c.Env...)
	}
	if strings.TrimSpace(c.WorkDir) != "" {
		cmd.Dir = c.WorkDir
	}

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return PluginManifest{}, nil, err
	}
	var stdinBuf bytes.Buffer
	line1, _ := json.Marshal(PluginRequest{Protocol: ProtocolVersionV1, ID: "1", Method: MethodManifest})
	line2, _ := json.Marshal(PluginRequest{Protocol: ProtocolVersionV1, ID: "2", Method: MethodCredentialRead, Params: paramsRaw})
	stdinBuf.Write(line1)
	stdinBuf.WriteByte('\n')
	stdinBuf.Write(line2)
	stdinBuf.WriteByte('\n')
	ZeroBytes(line2)

	cmd.Stdin = &stdinBuf
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		ZeroBytes(stdoutBuf.Bytes())
		return PluginManifest{}, nil, fmt.Errorf("plugin process failed: %w (stderr=%s)", err, strings.TrimSpace(stderrBuf.String()))
	}
	defer ZeroBytes(stdoutBuf.Bytes())

	lines := strings.Split(strings.TrimSpace(stdoutBuf.String()), "\n")
	if len(lines) < 2 {
		return PluginManifest{}, nil, fmt.Errorf("expected 2 RPC responses (manifest + credential.read), got %d", len(lines))
	}

	var resp1, resp2 PluginResponse
	if err := json.Unmarshal([]byte(lines[0]), &resp1); err != nil {
		return PluginManifest{}, nil, fmt.Errorf("decode plugin.manifest response: %w", err)
	}
	if !resp1.OK {
		return PluginManifest{}, nil, fmt.Errorf("plugin.manifest error: %v", resp1.Error)
	}
	var manifest PluginManifest
	if err := json.Unmarshal(resp1.Result, &manifest); err != nil {
		return PluginManifest{}, nil, err
	}
	if manifest.Protocol != ProtocolVersionV1 || !manifest.RAMOnly || !manifest.NoDiskWrites {
		return manifest, nil, fmt.Errorf("%s: plugin manifest missing mandatory ramOnly/noDiskWrites guarantees", ErrCodeBadProtocol)
	}

	if err := json.Unmarshal([]byte(lines[1]), &resp2); err != nil {
		return manifest, nil, fmt.Errorf("decode credential.read response: %w", err)
	}
	if !resp2.OK {
		if resp2.Error != nil {
			return manifest, nil, resp2.Error
		}
		return manifest, nil, errors.New("credential.read failed")
	}

	var cred CredentialReadResult
	if err := json.Unmarshal(resp2.Result, &cred); err != nil {
		return manifest, nil, err
	}
	mat := &SecretMaterial{
		Username:   []byte(cred.Username),
		Secret:     []byte(cred.Secret),
		Provider:   cred.Provider,
		Version:    cred.Version,
		TTLSeconds: cred.TTLSeconds,
	}
	return manifest, mat, nil
}
