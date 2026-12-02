//go:build gcp

package loader

import (
	"context"

	gcpsecretmanager "github.com/kahlstrm/secret-injector/internal/gcp/secretmanager"
)

// ErrGCPProjectRequired indicates a bare secret ref was used without a project.
var ErrGCPProjectRequired = gcpsecretmanager.ErrProjectRequired

func gcpProviders(gcp GCPOptions) []Provider {
	return []Provider{
		providerFunc{
			source: "gcp_secretmanager",
			// The resolver has no fallback path, so it reports no warnings.
			build: func(context.Context, WarningHandler) (Resolver, error) {
				return gcpsecretmanager.NewResolverFromOptions(gcpsecretmanager.Options{
					Project:         gcp.Project,
					CredentialsFile: gcp.CredentialsFile,
				}), nil
			},
		},
	}
}
