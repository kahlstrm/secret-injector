//go:build !gcp

package main

import (
	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

// Builds without the gcp tag link no Google Secret Manager provider, so they
// expose none of its flags either.
func gcpFlags() []cli.Flag { return nil }

func gcpOptions(*cli.Command) loader.GCPOptions { return loader.GCPOptions{} }
