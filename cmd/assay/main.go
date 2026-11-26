package main

import (
	"os"

	"github.com/assay-qa/assay/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
