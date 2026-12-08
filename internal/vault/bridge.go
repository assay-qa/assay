package vault

import (
	"context"
	"fmt"
	"strings"
)

// CredentialBridge dispatches `vault://`, `aws-sm://`, and `op://` references to external
// `agent-browser.plugin.v1` stdio plugins so credentials never touch disk or LLM context (SRS-028).
type CredentialBridge struct {
	Plugins map[string]*StdioPluginClient // scheme ("vault" | "aws-sm" | "op") -> stdio plugin client
}

// ResolveRef routes secretRef to the matching stdio plugin client and returns RAM-only SecretMaterial.
func (b *CredentialBridge) ResolveRef(ctx context.Context, secretRef, field, tenantID string) (PluginManifest, *SecretMaterial, error) {
	scheme := DetectScheme(secretRef)
	if scheme == "" {
		return PluginManifest{}, nil, fmt.Errorf("%s: unsupported vault secretRef scheme %q (expected vault://, aws-sm://, or op://)", ErrCodeBadProtocol, secretRef)
	}
	client, ok := b.Plugins[scheme]
	if !ok || client == nil {
		return PluginManifest{}, nil, fmt.Errorf("%s: no stdio plugin registered for scheme %q", ErrCodeVaultUnavailable, scheme)
	}
	return client.HandshakeAndReadCredential(ctx, CredentialReadParams{
		SecretRef: secretRef,
		Field:     field,
		TenantID:  tenantID,
	})
}

// DetectScheme identifies "vault", "aws-sm", or "op" from a secretRef URI.
func DetectScheme(secretRef string) string {
	low := strings.ToLower(strings.TrimSpace(secretRef))
	switch {
	case strings.HasPrefix(low, "vault://"):
		return "vault"
	case strings.HasPrefix(low, "aws-sm://"):
		return "aws-sm"
	case strings.HasPrefix(low, "op://"):
		return "op"
	default:
		return ""
	}
}
