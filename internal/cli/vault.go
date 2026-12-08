package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/assay-qa/assay/internal/vault"
)

func runVaultPlugin(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vault-plugin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	providerName := fs.String("provider", "hashicorp", "Vault adapter provider (hashicorp|aws|1password)")
	addr := fs.String("addr", "", "Vault / 1Password / AWS endpoint override")
	mount := fs.String("mount", "secret", "HashiCorp Vault KV v2 mount path")
	region := fs.String("region", "", "AWS region for aws provider")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	var prov vault.Provider
	switch strings.ToLower(strings.TrimSpace(*providerName)) {
	case "hashicorp", "vault", "hashicorp-vault":
		prov = vault.NewHashiCorpVaultProvider(vault.HashiCorpVaultConfig{
			Address: *addr,
			Mount:   *mount,
		})
	case "aws", "aws-sm", "aws-secrets-manager":
		prov = vault.NewAWSSecretsManagerProvider(vault.AWSSecretsManagerConfig{
			Region:   *region,
			Endpoint: *addr,
		})
	case "1password", "op":
		prov = vault.NewOnePasswordProvider(vault.OnePasswordConfig{
			ConnectHost: *addr,
		})
	default:
		fmt.Fprintf(stderr, "vault-plugin: unsupported provider %q (expected hashicorp, aws, or 1password)\n", *providerName)
		return ExitConfigOrInfra
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := vault.ServeStdio(ctx, os.Stdin, stdout, prov); err != nil && ctx.Err() == nil {
		fmt.Fprintf(stderr, "vault-plugin: %v\n", err)
		return ExitConfigOrInfra
	}
	return ExitOK
}
