package loader

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"

	awsconfig "github.com/kahlstrm/secret-injector/internal/aws/config"
	awssecretsmanager "github.com/kahlstrm/secret-injector/internal/aws/secretsmanager"
	awsssm "github.com/kahlstrm/secret-injector/internal/aws/ssm"
)

// AWSOptions configures AWS resolution for the built-in providers.
// It mirrors the internal AWS options so the two convert directly.
type AWSOptions struct {
	Profile string
	Region  string
}

// GCPOptions configures Google Secret Manager resolution. The provider is linked
// only into builds with the gcp tag; other builds ignore these options. It
// mirrors the internal Secret Manager options so the two convert directly.
type GCPOptions struct {
	// Project qualifies bare secret refs. Full resource names ignore it.
	Project string
	// CredentialsFile overrides Application Default Credentials discovery.
	CredentialsFile string
}

// ErrAWSRegionRequired indicates that configured AWS resolution has no region.
var ErrAWSRegionRequired = awsconfig.ErrRegionRequired

// DefaultOptions configures the built-in providers.
type DefaultOptions struct {
	AWS AWSOptions
	GCP GCPOptions
}

// Default creates a registry containing the built-in providers plus any extras.
// Extras replace built-ins when they use the same source.
func Default(onWarning WarningHandler, extra ...Provider) *Registry {
	return DefaultWithOptions(onWarning, DefaultOptions{}, extra...)
}

// DefaultWithOptions creates a configured registry containing the built-in
// providers plus any extras.
func DefaultWithOptions(onWarning WarningHandler, options DefaultOptions, extra ...Provider) *Registry {
	providers := defaultProviders(func(ctx context.Context) (aws.Config, error) {
		return awsconfig.Load(ctx, awsconfig.Options(options.AWS))
	}, options.GCP)
	providers = append(providers, extra...)
	return New(onWarning, providers...)
}

type providerFunc struct {
	source string
	build  func(context.Context, WarningHandler) (Resolver, error)
}

func (p providerFunc) Source() string { return p.source }

func (p providerFunc) Build(ctx context.Context, onWarning WarningHandler) (Resolver, error) {
	return p.build(ctx, onWarning)
}

func defaultProviders(loadAWSConfig func(context.Context) (aws.Config, error), gcp GCPOptions) []Provider {
	sharedAWSConfig := awsconfig.NewLoader(loadAWSConfig)

	providers := []Provider{
		providerFunc{
			source: "aws_ssm",
			build: func(ctx context.Context, onWarning WarningHandler) (Resolver, error) {
				cfg, err := sharedAWSConfig.Load(ctx)
				if err != nil {
					return nil, err
				}
				return awsssm.NewResolverFromAWSConfig(cfg, onWarning), nil
			},
		},
		providerFunc{
			source: "aws_secretsmanager",
			build: func(ctx context.Context, onWarning WarningHandler) (Resolver, error) {
				cfg, err := sharedAWSConfig.Load(ctx)
				if err != nil {
					return nil, err
				}
				return awssecretsmanager.NewResolverFromAWSConfig(cfg, onWarning), nil
			},
		},
	}
	return append(providers, gcpProviders(gcp)...)
}
