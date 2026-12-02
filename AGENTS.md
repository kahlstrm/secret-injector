# Repository Guidelines for Agentic Coding

This document provides guidelines for AI coding agents working in the `secret-injector` repository.

## Project Overview

**secret-injector** is a Go CLI tool that loads secrets from cloud providers (AWS SSM and AWS Secrets Manager, plus Google Secret Manager in builds with the `gcp` tag) and injects them into environment variables for child processes.

```
secret-injector/
├── cmd/secret-injector/   # CLI entry point (main package)
├── pkg/                   # Public libraries (config parsing, loader interfaces)
│   ├── config/            # YAML/JSON config parsing and validation
│   ├── loader/            # Provider, Resolver, and registry APIs; built-in providers
│   └── util/              # Small utility packages
├── internal/              # Private implementation details
│   ├── aws/               # Shared AWS internals and service resolvers
│   │   ├── config/        # Shared AWS SDK config loading
│   │   ├── secretsmanager/# AWS Secrets Manager resolver
│   │   └── ssm/           # AWS SSM resolver
│   ├── gcp/
│   │   └── secretmanager/ # Google Secret Manager resolver (gcp build tag)
│   └── testutil/          # Test helpers (LocalStack setup, AWS profiles)
│       └── resolvercontract/ # Contract every backend resolver must pass
├── docs/                  # Backend variants and release runbook
├── examples/              # Sample configurations
└── bin/                   # Build output directory
```

## Build, Test & Development Commands

### Quick Reference

| Command | Description |
|---------|-------------|
| `make build` | Build binary to `bin/secret-injector` |
| `make test` | Run all unit tests |
| `make lint` | Run golangci-lint |
| `make fmt` | Format all Go files |
| `make vet` | Run go vet |
| `make coverage` | Generate coverage.out |
| `make coverhtml` | Generate HTML coverage report |
| `make itest` | Run integration tests (requires Docker) |

### Backend Variants

The default build links only the AWS backends. Google Secret Manager is gated
behind the `gcp` build tag (see `docs/backend-variants.md`), so untagged commands
do not compile or test its wiring. Pass `TAGS=gcp` to `make test`, `vet`, `lint`,
`build`, or `itest` for that variant, and run both when touching `pkg/loader`,
`pkg/config`, `cmd/secret-injector`, or `internal/gcp`. The default build must not
import any Google package; CI checks this.

### Running a Single Test

```bash
# Run a specific test by name
go test -run TestRegistry_ResolveAll_GroupsBySourceAndCallsOnce ./pkg/loader

# Run with verbose output
go test -v -run TestLoad_Errors ./pkg/config
```

### Integration Tests

Integration tests use the `integration` build tag and require Docker (testcontainers):

```bash
make itest                                                      # Run all
go test -tags=integration -run TestIntegration_ExecWithSSM ./cmd/...    # Run specific
```

### Go Dependency Updates

After manually changing `go.mod` or `go.sum`, refresh the `vendorHash` in
`flake.nix` and run `nix flake check -L`. The vendor-hash workflow only updates
pull requests authored by Dependabot, so manual dependency pull requests must
include the refreshed hash.

## Code Style Guidelines

### Import Ordering

Imports must be grouped: (1) stdlib, (2) external deps, (3) internal packages. Use aliases to avoid stuttering (e.g., `cfgpkg "github.com/kahlstrm/secret-injector/pkg/config"`).

### Naming Conventions

| Element | Convention | Example |
|---------|------------|---------|
| Packages | short, lowercase | `loader`, `config`, `ssm` |
| Exported | PascalCase | `Provider`, `Resolver` |
| Unexported | camelCase | `ssmClient`, `loadConfigFromInput` |
| Constructors | `NewType(...)` | `NewResolver(...)`, `NewResolverFromAWSConfig(...)` |
| Sentinel errors | `var ErrX = errors.New(...)` | `var ErrUnknownSource = ...` |
| CLI flags | kebab-case | `--config-file`, `--config` |
| Env vars | UPPER_SNAKE_CASE | `AWS_REGION`, `CGO_ENABLED` |

### Interface Design

Define small interfaces at the point of use for testability:

```go
type ssmClient interface {
    GetParameters(ctx context.Context, params *awsssm.GetParametersInput, ...) (*awsssm.GetParametersOutput, error)
    GetParameter(ctx context.Context, params *awsssm.GetParameterInput, ...) (*awsssm.GetParameterOutput, error)
}
```

## Error Handling

### Sentinel Errors

```go
var ErrUnknownSource = errors.New("unknown source")
// Usage: return fmt.Errorf("%w: %s", ErrUnknownSource, entry.Source)
```

### Error Wrapping

- Use `%w` to wrap errors and preserve the chain
- Include context about what failed, not internal values
- **Never include secret values in error messages**

### Fail-Fast Validation

Validate inputs early and return errors immediately.

## Testing Guidelines

### Test File Location

Tests live next to code as `*_test.go`. Integration tests use `//go:build integration`.

### Backend Integration Requirements

- Backend integrations are mandatory.
- Any new backend implementation or backend behavior change must include integration tests.
- Unit tests alone are not sufficient for backend-related work.
- Backend-related changes are incomplete until integration tests are added/updated and `make itest` passes.

### Test Structure

Use table-driven tests:

```go
func TestLoad(t *testing.T) {
    tests := []struct {
        name      string
        input     string
        wantEntry Entry
        wantErr   bool
    }{
        {
            name:      "valid ssm",
            input:     `{"secrets":{"API_KEY":{"source":"aws_ssm","ref":"/path/to/secret"}}}`,
            wantEntry: Entry{Source: "aws_ssm", Ref: "/path/to/secret"},
        },
        {name: "missing secrets", input: `{}`, wantErr: true},
    }
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            got, err := Load(strings.NewReader(tt.input))
            if tt.wantErr {
                require.Error(t, err)
                return
            }
            require.NoError(t, err)
            assert.Equal(t, tt.wantEntry, got.Secrets["API_KEY"])
        })
    }
}
```

### testify Usage

- `require.*` — fails immediately (use for setup, prerequisites)
- `assert.*` — continues test (use for multiple assertions)

### Mocking

Create fake implementations of interfaces for unit tests:

```go
type fakeLoader struct {
    source string
    result map[string]string
    err    error
}
func (f *fakeLoader) Source() string { return f.source }
func (f *fakeLoader) Resolve(_ context.Context, refs []string) (map[string]string, error) {
    return f.result, f.err
}
```

### Coverage

Target ≥80% in core packages (`pkg/loader`, `pkg/config`, `internal/aws/ssm`).

## Commit & Pull Request Guidelines

### Commit Messages

Follow Conventional Commits: `feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`, `ci:`. Use scope when helpful: `feat(loader): add SSM batch fetch`.

### Pull Request Checklist

- [ ] Tests added/updated for new functionality
- [ ] `make fmt && make vet && make lint` passes
- [ ] `make test` passes
- [ ] No secret values in logs, errors, or debug output
- [ ] README/CLI help updated if flags changed

## Security Guidelines

- **Never log or print secret values** — redact in errors and debug output
- **Prefer IAM roles** over static credentials
- **Validate all inputs** — fail fast on missing or malformed config
- **Keep cloud clients in `internal/`** — isolate external dependencies
