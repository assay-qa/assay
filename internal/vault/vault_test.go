package vault

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStdioPluginHelperProcess(t *testing.T) {
	mode := os.Getenv("ASSAY_VAULT_TEST_HELPER")
	if mode == "" {
		return
	}
	var provider Provider
	switch mode {
	case "hashicorp":
		provider = NewHashiCorpVaultProvider(HashiCorpVaultConfig{
			Address: os.Getenv("TEST_VAULT_ADDR"),
			Token:   os.Getenv("TEST_VAULT_TOKEN"),
		})
	case "aws":
		provider = NewAWSSecretsManagerProvider(AWSSecretsManagerConfig{
			Endpoint:        os.Getenv("TEST_AWS_ENDPOINT"),
			Region:          "us-east-1",
			AccessKeyID:     "AKIA_TEST_VAULT",
			SecretAccessKey: "SECRET_KEY_TEST_VAULT",
		})
	case "1password":
		provider = NewOnePasswordProvider(OnePasswordConfig{
			ConnectHost: os.Getenv("TEST_OP_HOST"),
			Token:       os.Getenv("TEST_OP_TOKEN"),
		})
	default:
		os.Exit(2)
	}
	if err := ServeStdio(context.Background(), os.Stdin, os.Stdout, provider); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestOutOfProcessVaultPluginsHandshakeAndZeroDiskWrites(t *testing.T) {
	// 1. Mock HashiCorp Vault KV v2 API
	hvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != "hvs.test-token" || r.URL.Path != "/v1/secret/data/qa/staging" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"lease_duration": 300,
			"data": map[string]any{
				"metadata": map[string]any{"version": 4},
				"data": map[string]any{
					"username": "qa.vault@acme.test",
					"password": "Vault!RAMOnly#Password99",
				},
			},
		})
	}))
	defer hvSrv.Close()

	// 2. Mock AWS Secrets Manager endpoint verifying SigV4 AWS4-HMAC-SHA256 Authorization header
	var awsSawSigV4 bool
	awsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") &&
			r.Header.Get("X-Amz-Target") == "secretsmanager.GetSecretValue" {
			awsSawSigV4 = true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"VersionId":    "v-aws-7",
			"SecretString": `{"username":"aws.bot@acme.test","password":"AWS!RAMOnly#Password42"}`,
		})
	}))
	defer awsSrv.Close()

	// 3. Mock 1Password Connect REST API
	opSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer op-tok-test" || r.URL.Path != "/v1/vaults/qa-vault/items/login-item" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": 2,
			"fields": []map[string]any{
				{"id": "u", "label": "username", "purpose": "USERNAME", "value": "op.user@acme.test"},
				{"id": "p", "label": "password", "purpose": "PASSWORD", "value": "OP!RAMOnly#Password77"},
			},
		})
	}))
	defer opSrv.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	monitoredDir := t.TempDir()

	bridge := &CredentialBridge{
		Plugins: map[string]*StdioPluginClient{
			"vault": {
				Command: exe,
				Args:    []string{"-test.run=^TestStdioPluginHelperProcess$"},
				WorkDir: monitoredDir,
				Env: []string{
					"ASSAY_VAULT_TEST_HELPER=hashicorp",
					"TEST_VAULT_ADDR=" + hvSrv.URL,
					"TEST_VAULT_TOKEN=hvs.test-token",
				},
			},
			"aws-sm": {
				Command: exe,
				Args:    []string{"-test.run=^TestStdioPluginHelperProcess$"},
				WorkDir: monitoredDir,
				Env: []string{
					"ASSAY_VAULT_TEST_HELPER=aws",
					"TEST_AWS_ENDPOINT=" + awsSrv.URL,
				},
			},
			"op": {
				Command: exe,
				Args:    []string{"-test.run=^TestStdioPluginHelperProcess$"},
				WorkDir: monitoredDir,
				Env: []string{
					"ASSAY_VAULT_TEST_HELPER=1password",
					"TEST_OP_HOST=" + opSrv.URL,
					"TEST_OP_TOKEN=op-tok-test",
				},
			},
		},
	}

	// Verify HashiCorp Vault out-of-process stdio handshake + RAM zeroing.
	manHV, matHV, err := bridge.ResolveRef(context.Background(), "vault://secret/qa/staging", "", "acme")
	if err != nil {
		t.Fatalf("ResolveRef hashicorp: %v", err)
	}
	if manHV.Protocol != ProtocolVersionV1 || !manHV.RAMOnly || !manHV.NoDiskWrites || !manHV.ZeroLLMExport {
		t.Fatalf("unexpected plugin manifest: %+v", manHV)
	}
	if string(matHV.Username) != "qa.vault@acme.test" || string(matHV.Secret) != "Vault!RAMOnly#Password99" || matHV.Version != "4" {
		t.Fatalf("unexpected hashicorp secret material: user=%q provider=%q ver=%q", string(matHV.Username), matHV.Provider, matHV.Version)
	}
	secretRef := matHV.Secret
	matHV.Wipe()
	for _, b := range secretRef {
		if b != 0 {
			t.Fatal("expected Wipe() to overwrite secret bytes in RAM with zeroes")
		}
	}

	// Verify AWS Secrets Manager out-of-process stdio handshake + SigV4.
	manAWS, matAWS, err := bridge.ResolveRef(context.Background(), "aws-sm://prod/qa/login", "", "acme")
	if err != nil {
		t.Fatalf("ResolveRef aws-sm: %v", err)
	}
	if !awsSawSigV4 || manAWS.Provider != "aws-secrets-manager" || string(matAWS.Secret) != "AWS!RAMOnly#Password42" {
		t.Fatalf("unexpected AWS Secrets Manager result: sigV4=%t man=%+v", awsSawSigV4, manAWS)
	}
	matAWS.Wipe()

	// Verify 1Password Connect out-of-process stdio handshake.
	manOP, matOP, err := bridge.ResolveRef(context.Background(), "op://qa-vault/login-item", "", "acme")
	if err != nil {
		t.Fatalf("ResolveRef op: %v", err)
	}
	if manOP.Provider != "1password" || string(matOP.Secret) != "OP!RAMOnly#Password77" {
		t.Fatalf("unexpected 1Password result: man=%+v user=%q", manOP, string(matOP.Username))
	}
	matOP.Wipe()

	// Assert ZERO files were written anywhere under monitoredDir across all 3 out-of-process Vault calls.
	var filesFound []string
	_ = filepath.WalkDir(monitoredDir, func(p string, d os.DirEntry, wErr error) error {
		if wErr == nil && p != monitoredDir {
			filesFound = append(filesFound, p)
		}
		return nil
	})
	if len(filesFound) > 0 {
		t.Fatalf("expected ZERO disk writes during out-of-process Vault resolution, found: %v", filesFound)
	}
}
