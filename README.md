# secret-injector

`secret-injector` resolves secrets from AWS and Google Cloud and exposes them as environment variables to a child process. It can also validate configurations or print resolved values for CI and shell workflows.

Supported backends:

- AWS Systems Manager Parameter Store (`aws_ssm`)
- AWS Secrets Manager (`aws_secretsmanager`)
- Google Secret Manager (`gcp_secretmanager`), in the `gcp` variant only

The default build links only the AWS backends. Google Secret Manager ships in a separate `gcp` variant, so AWS-only users do not carry its dependencies. See [Variants](#variants).

## Quick Start

Install the CLI:

```sh
go install github.com/kahlstrm/secret-injector/cmd/secret-injector@latest
```

Create `secret-injector.yaml`:

```yaml
secrets:
  DATABASE_PASSWORD:
    source: aws_ssm
    ref: /app/{{.STAGE}}/db/password
```

Run an application with the resolved secret:

```sh
secret-injector exec --var STAGE=prod -- ./myapp
```

`DATABASE_PASSWORD` is added to the child process environment, replacing an inherited value with the same name.

## Installation

### Variants

| Variant | Backends | Go build tags | Release archive | Container image tag |
| --- | --- | --- | --- | --- |
| default | `aws_ssm`, `aws_secretsmanager` | none | `secret-injector_<version>_<os>_<arch>.tar.gz` | `<version>`, `latest` |
| `gcp` | the above plus `gcp_secretmanager` | `gcp` | `secret-injector-gcp_<version>_<os>_<arch>.tar.gz` | `<version>-gcp`, `latest-gcp` |

Both variants install a binary named `secret-injector`. A config that names a backend the binary was not built with fails validation and lists the backends it does have:

```
environment variable "API_KEY": unknown source "gcp_secretmanager": supported sources are 'aws_secretsmanager', 'aws_ssm'
```

The default variant also has no `--gcp-*` flags. See [per-backend distribution](docs/backend-variants.md) for the reasoning.

### Go

```sh
go install github.com/kahlstrm/secret-injector/cmd/secret-injector@latest

# With Google Secret Manager
go install -tags gcp github.com/kahlstrm/secret-injector/cmd/secret-injector@latest
```

### Prebuilt Binaries

Download archives and `checksums.txt` from [GitHub Releases](https://github.com/kahlstrm/secret-injector/releases). Release binaries are available for Linux and macOS on `amd64` and `arm64`, in both [variants](#variants).

### Verifying Downloads

Releases after v0.2.0 carry GitHub build provenance, which records the repository, workflow, and commit an artifact was built from. Check it with the GitHub CLI before trusting a download. Require the release workflow as the signer and the release's commit as the source, so that an attestation made by any other workflow or for any other commit of the repository does not pass:

```sh
commit=$(gh api repos/kahlstrm/secret-injector/commits/v<version> --jq .sha)

gh attestation verify secret-injector_<version>_linux_amd64.tar.gz \
  --repo kahlstrm/secret-injector \
  --signer-workflow kahlstrm/secret-injector/.github/workflows/release.yml \
  --source-digest "$commit"
```

Verify an image by its digest and run it by that digest: a tag can be pointed at another image after it has been checked.

```sh
gh attestation verify oci://ghcr.io/kahlstrm/secret-injector@sha256:<digest> \
  --repo kahlstrm/secret-injector \
  --signer-workflow kahlstrm/secret-injector/.github/workflows/release.yml \
  --source-digest "$commit"
```

`checksums.txt` is published next to the archives it describes, so on its own it detects a corrupted download, not a replaced one.

### Container Image

The GHCR image supports `linux/amd64` and `linux/arm64`. It is intended as a binary source for multi-stage builds:

```dockerfile
FROM ghcr.io/kahlstrm/secret-injector:0.1.1 AS secret-injector

FROM alpine:3.22
COPY --from=secret-injector /secret-injector /usr/local/bin/secret-injector
```

Stable releases update `ghcr.io/kahlstrm/secret-injector:latest`. Use a version tag for reproducible builds. Prereleases do not update `latest`.

For Google Secret Manager, use the `gcp` image tags: `ghcr.io/kahlstrm/secret-injector:<version>-gcp`, or `latest-gcp` for the newest stable release.

## Configuration

Configuration is YAML or JSON with a required `secrets` map. Each key is the environment variable to populate.

```yaml
secrets:
  DATABASE_PASSWORD:
    source: aws_ssm
    ref: /app/{{.STAGE}}/db/password
  API_KEY:
    source: aws_secretsmanager
    ref: app/{{.STAGE}}/api-key
    optional: true
```

| Field | Required | Description |
| --- | --- | --- |
| `source` | Yes | Backend identifier: `aws_ssm`, `aws_secretsmanager`, or `gcp_secretmanager` |
| `ref` | Yes | Backend-specific parameter or secret identifier |
| `optional` | No | Skip a missing value with a warning instead of failing; defaults to `false` |

Complete configurations are in [`examples/`](examples).

A resolved value that contains a NUL byte is rejected by every command, because no environment can hold it. The error names the variable, or for Google Secret Manager the ref, and never the value. Required entries fail resolution when their refs are missing. Optional entries are omitted and produce a warning on stderr. Unknown fields, invalid environment variable names, unsupported sources, and empty refs are rejected during validation.

### Ref Templates

Refs are Go `text/template` expressions. Values come only from repeatable `--var NAME=VALUE` flags:

```yaml
secrets:
  API_KEY:
    source: aws_secretsmanager
    ref: app/{{if eq .STAGE "prod"}}stable{{else}}preview{{end}}/api-key
  REGION_KEY:
    source: aws_ssm
    ref: /shared/{{.AWS_REGION}}/key
```

```sh
secret-injector validate \
  --var STAGE=prod \
  --var AWS_REGION=eu-west-1
```

Missing template variables and refs that become empty after rendering fail validation. A `--var` value that contains a control character or a `..` path segment is rejected. Environment variables are not imported into template data automatically; pass them explicitly, for example `--var AWS_REGION="$AWS_REGION"`.

Values are inserted into refs as given. Treat them as part of the secret's address: a value taken from a branch name, a tenant ID, or any other input the operator does not control decides which secret is read, within what the injector's credentials allow. On AWS, where names are hierarchical, a value containing `/` selects a deeper path. Validate such input before passing it, for example against a list of known stages.

## AWS Setup

The built-in providers use the AWS SDK default configuration chain. Standard AWS environment variables, shared configuration and credential files, SSO profiles, web identity, and workload IAM roles work without project-specific flags.

For example:

```sh
AWS_PROFILE=development AWS_REGION=eu-west-1 \
  secret-injector exec -- ./myapp
```

AWS configuration and ref-template variables are separate concerns. Setting `AWS_REGION` configures the SDK, but a ref containing `{{.AWS_REGION}}` still requires `--var AWS_REGION="$AWS_REGION"`.

### Separate AWS Configuration

Use an injector-specific profile when the child process has different AWS settings, such as LocalStack credentials and endpoints:

```sh
AWS_ENDPOINT_URL=http://localhost:4566 \
AWS_ACCESS_KEY_ID=test \
AWS_SECRET_ACCESS_KEY=test \
SECRET_INJECTOR_AWS_PROFILE=production \
secret-injector exec -- ./myapp
```

Selecting a profile this way uses its credential chain and isolates secret resolution from ordinary AWS region and configured endpoint environment variables. Ambient static credentials are used only when the profile explicitly selects `Environment` as its credential source; a profile without a credential source can still fall back to container or instance-role credentials. Region and endpoints defined by the selected profile remain available to the injector; the profile must define a region unless `--aws-region` is set. The child process still receives its original environment unchanged.

This isolation keeps a workstation's or a child application's AWS settings from redirecting secret resolution. It is not a boundary against an environment someone else controls. Secret resolution still reads these from the environment when a profile is selected:

- `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE`, which locate the files the profile is read from.
- `AWS_CA_BUNDLE`, which adds trusted certificate authorities.
- `HTTPS_PROXY`, `HTTP_PROXY`, and `NO_PROXY`, which route the requests.
- Container and instance credential settings, for a profile without a credential source.

Whoever sets those decides which endpoint is trusted and which credentials are used.

| Flag | Environment variable | Description |
| --- | --- | --- |
| `--aws-profile` | `SECRET_INJECTOR_AWS_PROFILE` | Shared AWS configuration profile used for secret resolution |
| `--aws-region` | `SECRET_INJECTOR_AWS_REGION` | Region override used for secret resolution |

Flags take precedence over their environment variables. Without an injector-specific profile, the normal AWS default configuration chain remains active; a region override by itself does not isolate endpoints.

| Source | Accepted ref | AWS API access |
| --- | --- | --- |
| `aws_ssm` | Parameter name or ARN, optionally followed by `:version` or `:label` | `ssm:GetParameters`; fallback may use `ssm:GetParameter` |
| `aws_secretsmanager` | Secret name, ARN, or partial ARN | `secretsmanager:BatchGetSecretValue`; fallback may use `secretsmanager:GetSecretValue` |

SSM parameters are requested with decryption enabled. A ref that selects a version or label which does not exist is treated like a missing parameter. Refs to the same parameter, such as its name, a pinned version, and its ARN, are fetched in separate requests so each binding receives the value it asked for. Secrets Manager supports `SecretString`; binary secrets are rejected. Customer-managed KMS keys may also require `kms:Decrypt`.

### Google Secret Manager

Requires the `gcp` [variant](#variants).

```yaml
secrets:
  MODEM_PASSWORD:
    source: gcp_secretmanager
    ref: cable-modem
  API_KEY:
    source: gcp_secretmanager
    ref: projects/my-project/secrets/api-key/versions/3
```

Refs are either a bare secret name, qualified by `--gcp-project` and pinned to the latest version, or a full resource name. A ref without a `/versions/` suffix resolves `latest`. A ref that does not come out as exactly one secret version name, for instance because a substituted variable added a path segment, is rejected before any request is sent. The same goes for a `--gcp-project` value that is more than one project ID. Regional secrets (`projects/<project>/locations/<location>/secrets/...`) are not supported and are rejected: they are served only by their region's endpoint.

| Flag | Environment variable | Description |
| --- | --- | --- |
| `--gcp-project` | `SECRET_INJECTOR_GCP_PROJECT`, then `GOOGLE_CLOUD_PROJECT` | Project qualifying bare secret refs |
| `--gcp-credentials-file` | `SECRET_INJECTOR_GCP_CREDENTIALS_FILE` | Service account key file, overriding Application Default Credentials |

A project must be set for bare refs; full resource names carry their own. The flag wins, then `SECRET_INJECTOR_GCP_PROJECT`, then `GOOGLE_CLOUD_PROJECT`, which is read when something has exported it. Note that neither `gcloud auth application-default login` nor Cloud Run exports it, so on those the project still has to be set explicitly. It is not derived from credentials or the metadata server, which keeps a bare ref with no project reporting a missing project rather than an authentication failure.

Credentials come from Application Default Credentials unless `--gcp-credentials-file` is set, so `GOOGLE_APPLICATION_CREDENTIALS`, `gcloud auth application-default login`, and workload identity all work unchanged. `--gcp-credentials-file` accepts a service account key only. It authenticates with tokens signed locally by that key, so the `token_uri` the file names is never contacted. Other credential types, such as workload identity federation or impersonation configurations, name the URLs that tokens are requested from, so they are accepted only through Application Default Credentials. Access requires `secretmanager.versions.access` on each secret.

Secret Manager has no batch access API, so refs are resolved one request at a time. Payloads are verified against the CRC32C checksum the API returns, and are rejected if they contain a NUL byte or invalid UTF-8, since neither survives being an environment variable.

The Google SDK's `GOOGLE_SDK_GO_LOGGING_LEVEL` debug logging is disabled for secret resolution: at debug level it prints response bodies, which here are the secret payloads and access tokens. For the same reason an error for a failed request reports the HTTP status and status code, or the network failure, and never repeats text from a response, the API's own error message included.

## Commands

Commands load `./secret-injector.yaml` by default. Override it with one of:

- `--config-file <path>` or `-f <path>`
- `--config-file -` for stdin
- `--config '<inline YAML or JSON>'`

Use repeatable `--var NAME=VALUE` flags when refs contain templates.

`fetch` and `exec` accept `--timeout DURATION` (or `SECRET_INJECTOR_TIMEOUT`), such as `30s` or `2m`, to give up when resolving all secrets takes longer. There is no overall limit by default. Each request is still bounded on its own: an AWS request attempt fails when the service has not started answering within 30 seconds or has not finished within 60, and is then subject to the SDK's retries; a Google Secret Manager lookup fails after 60 seconds, retries included, with or without `--timeout`. These limits, `--timeout` included, apply to requests. They do not interrupt reading a local file, such as a credentials file on an unresponsive network mount. Set `--timeout` where a hung start is worse than a failed one, for example in a container entrypoint.

### Validate

Parse configuration and render ref templates without contacting any backend:

```sh
secret-injector validate --var STAGE=prod
```

Add `--print` to print the parsed configuration as JSON with rendered refs. It does not print resolved secret values. `--debug` is accepted as an alias.

### Fetch

Resolve and print environment variable bindings:

```sh
# Raw KEY=VALUE lines
secret-injector fetch --format=env

# JSON object
secret-injector fetch --format=json

# POSIX shell-quoted exports
secret-injector fetch --format=export
```

The default format is `env`. It prints values unquoted, one per line, so `fetch` fails rather than print a value that contains a line break; use `export` or `json` for multi-line secrets. Use `export` rather than `env` when evaluating output in a shell:

```sh
eval "$(secret-injector fetch --format=export)"
```

### Exec

Resolve secrets and replace the current process with a child command:

```sh
secret-injector exec -- ./myapp --flag value
```

The `--` delimiter separates secret-injector options from the child command and its arguments. Write it: everything after it reaches the child exactly as written, except for the shell completion request described below. Without it, everything from the command name onwards still belongs to the child, so an argument such as `--config` after the command is passed to it and never changes how secret-injector itself is configured. There are two cases secret-injector cannot read that way: a command whose first argument is `--`, and one whose first argument is blank and followed by something that looks like an option. It refuses those instead of guessing; write the delimiter. The delimiter also keeps a command whose name starts with `-` from being read as an option. The command can have any name, `help` included.

Shell completion covers secret-injector's own options only. The completion scripts ask for suggestions by appending `--generate-shell-completion` to the line typed so far, so a command line that ends with that argument is always answered as a completion request and never starts the command. A command therefore cannot be given `--generate-shell-completion` as its last argument.

Once the command starts it replaces secret-injector, so its exit status and signals reach the caller directly. When secret-injector fails before that, because the configuration is invalid, a secret cannot be resolved, or the command cannot be started, it prints the reason to stderr and exits with status 1. A wrapper that must tell the two apart has to read stderr, since a command can exit with status 1 itself. Except for shell completion requests, status 0 from `exec` with a command always means the command started and exited with 0: `exec --help` prints help only when no command follows it, and is an error otherwise.

Resolved secrets overwrite inherited variables with the same name. Pass `--keep-existing` to keep every variable that is already set to a non-empty value:

```sh
API_KEY=local-value secret-injector exec --keep-existing -- ./myapp
```

A kept variable is not looked up at all, so a local value works even when the remote secret does not exist or is not accessible. Unset and empty variables are still resolved, which lets a Docker Compose service forward an optional override as `API_KEY: ${OVERRIDE_API_KEY:-}`.

The command inherits the rest of the environment unchanged, including the credentials secret-injector itself used. It can therefore read anything those credentials allow, not only the configured secrets. Pass `--unset NAME`, once per variable, to remove inherited variables before the command starts:

```sh
secret-injector exec \
  --unset AWS_ACCESS_KEY_ID \
  --unset AWS_SECRET_ACCESS_KEY \
  --unset AWS_SESSION_TOKEN \
  -- ./myapp
```

`--unset` applies to the inherited environment only: a secret resolved under the same name is still set, and `--keep-existing` does not keep a variable that is being removed. Credentials that do not come from environment variables, such as an instance role, remain reachable by the command.

When an `optional` secret is not found and a variable of the same name is inherited with a non-empty value, the command sees the inherited value and secret-injector prints a warning. Add `--unset NAME` if the command should not receive a value from outside the secret store.

### Version

```sh
secret-injector --version
```

## Library Usage

The configuration and loader packages can be used directly:

```go
import (
	"github.com/kahlstrm/secret-injector/pkg/config"
	"github.com/kahlstrm/secret-injector/pkg/loader"
)

registry := loader.Default(nil)

cfg, err := config.Load(
	reader,
	config.WithVars(map[string]string{"STAGE": "prod"}),
	config.WithSourceValidator(registry.ValidateSource),
)
if err != nil {
	return err
}

secrets, err := registry.ResolveAll(ctx, cfg)
```

Custom providers can be added to `loader.New` or supplied as extras to `loader.Default`.
Use `loader.DefaultWithOptions` to select an AWS profile or region; it applies the same AWS isolation and validation behavior as the CLI flags.

## Development

```sh
make build    # Build bin/secret-injector
make test     # Run unit tests
make lint     # Run golangci-lint
make itest    # Run integration tests with Docker
```

These build and test the default variant. Add `TAGS=gcp` to any of them for the `gcp` variant, for example `make test TAGS=gcp`. CI runs both.

See the [release runbook](docs/release.md) for release and artifact verification details. Concrete future work is tracked in [GitHub Issues](https://github.com/kahlstrm/secret-injector/issues).

## License

[MIT](LICENSE)
