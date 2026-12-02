package loader

import (
	"context"
	"errors"
)

// WarningHandler receives non-fatal warnings encountered during secret resolution.
type WarningHandler func(context.Context, string)

// Resolver resolves one or more secret refs for a single source.
type Resolver interface {
	// Resolve takes one or more refs and returns a map of ref -> value.
	// Implementations should not return secret values in wrapped error strings.
	Resolve(ctx context.Context, refs []string) (map[string]string, error)
}

// Provider builds a resolver for a single config source.
type Provider interface {
	// Source returns the config source this provider supports (for example, "aws_ssm").
	Source() string

	// Build constructs a resolver for Source. The registry calls this lazily on first use.
	Build(ctx context.Context, onWarning WarningHandler) (Resolver, error)
}

// ErrUnknownSource indicates that a secret references an unsupported source.
var ErrUnknownSource = errors.New("unknown source")
