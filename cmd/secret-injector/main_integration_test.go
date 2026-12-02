//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssecretsmanager "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kahlstrm/secret-injector/internal/testutil"
)

var (
	testBinary string
	testLS     *testutil.LocalStackContainer
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "secret-injector-integration-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "failed to create temp directory: %v\n", err)
		os.Exit(1)
	}
	testBinary = filepath.Join(tmpDir, "secret-injector")
	// Build the variant this test binary was compiled as, so the tests exercise
	// the same backends they expect.
	cmd := exec.Command("go", "build", "-tags", variantBuildTags, "-o", testBinary, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "failed to build secret-injector: %v: %s\n", err, out)
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	testLS, err = testutil.SetupLocalStack(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "failed to start LocalStack: %v\n", err)
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}

	code := m.Run()

	_ = testLS.Terminate(ctx)
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

// seedParameter creates or overwrites an SSM parameter.
func seedParameter(t *testing.T, ctx context.Context, client *awsssm.Client, name, value string) {
	t.Helper()
	_, err := client.PutParameter(ctx, &awsssm.PutParameterInput{
		Name:      aws.String(name),
		Type:      ssmtypes.ParameterTypeSecureString,
		Value:     aws.String(value),
		Overwrite: aws.Bool(true),
	})
	require.NoError(t, err)
}

// localstackEnv is a minimal child environment that points the AWS SDK at the
// shared LocalStack container.
func localstackEnv(t *testing.T, extra ...string) []string {
	t.Helper()

	return append([]string{
		"AWS_ACCESS_KEY_ID=test",
		"AWS_SECRET_ACCESS_KEY=test",
		"AWS_REGION=us-east-1",
		"AWS_ENDPOINT_URL=" + testLS.MustEndpoint(t, context.Background()),
		"PATH=/usr/bin:/bin",
	}, extra...)
}

// runBinary runs the CLI under test with env as its whole environment, or the
// test's own when env is nil, and returns what it wrote.
func runBinary(t *testing.T, env []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()

	cmd := exec.Command(testBinary, args...)
	cmd.Env = env
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// unreachableEndpoint stands in for a developer's LocalStack: reachable-looking
// but dead, so a passing test proves resolution used the selected profile.
const unreachableEndpoint = "http://127.0.0.1:1"

func writeIntegrationAWSProfile(t *testing.T, endpoint string) string {
	t.Helper()

	return testutil.WriteSharedConfig(t, fmt.Sprintf(`[profile injector]
region = us-east-1
endpoint_url = %s
aws_access_key_id = profile-key
aws_secret_access_key = profile-secret
`, endpoint))
}

func writeIntegrationAssumeRoleAWSProfile(t *testing.T, endpoint string) string {
	t.Helper()

	return testutil.WriteSharedConfig(t, fmt.Sprintf(`[profile source]
aws_access_key_id = source-key
aws_secret_access_key = source-secret

[profile injector]
region = us-east-1
endpoint_url = %s
role_arn = arn:aws:iam::000000000000:role/secret-injector-test
source_profile = source
`, endpoint))
}

// isolatedAWSEnv builds a child environment whose ambient AWS settings are all
// unusable, leaving the selected profile as the only way resolution can succeed.
func isolatedAWSEnv(t *testing.T, configPath string, extra ...string) []string {
	t.Helper()

	return append([]string{
		"AWS_ACCESS_KEY_ID=ambient-key",
		"AWS_SECRET_ACCESS_KEY=ambient-secret",
		"AWS_REGION=eu-north-1",
		"AWS_ENDPOINT_URL=" + unreachableEndpoint,
		"AWS_CONFIG_FILE=" + configPath,
		"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(t.TempDir(), "credentials"),
		"PATH=/usr/bin:/bin",
	}, extra...)
}

func TestIntegration_ExecWithIsolatedAWSProfile(t *testing.T) {
	ctx := context.Background()
	cfg := testLS.MustAWSConfig(t, ctx)
	ssmClient := awsssm.NewFromConfig(cfg)
	secretsManagerClient := awssecretsmanager.NewFromConfig(cfg)
	endpoint := testLS.MustEndpoint(t, ctx)
	seedParameter(t, ctx, ssmClient, "/isolated-profile/value", "resolved")
	_, err := secretsManagerClient.CreateSecret(ctx, &awssecretsmanager.CreateSecretInput{
		Name:         aws.String("isolated-profile-secret"),
		SecretString: aws.String("secret-resolved"),
	})
	require.NoError(t, err)

	configJSON := `{"secrets":{"VALUE":{"source":"aws_ssm","ref":"/isolated-profile/value"},"SECRET_VALUE":{"source":"aws_secretsmanager","ref":"isolated-profile-secret"}}}`
	cmd := exec.Command(testBinary, "exec", "--config", configJSON, "--", "sh", "-c", `printf '%s|%s|%s|%s|%s\n' "$VALUE" "$SECRET_VALUE" "$AWS_ENDPOINT_URL" "$AWS_ACCESS_KEY_ID" "$AWS_REGION"`)
	cmd.Env = isolatedAWSEnv(t, writeIntegrationAWSProfile(t, endpoint),
		"AWS_ENDPOINT_URL_SSM="+unreachableEndpoint,
		"AWS_ENDPOINT_URL_SECRETS_MANAGER="+unreachableEndpoint,
		"AWS_USE_FIPS_ENDPOINT=true",
		"AWS_USE_DUALSTACK_ENDPOINT=true",
		"AWS_RETRY_MODE=adaptive",
		"SECRET_INJECTOR_AWS_PROFILE=injector",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	require.NoError(t, err, "exec failed: stderr=%s", stderr.String())
	assert.Equal(t, "resolved|secret-resolved|"+unreachableEndpoint+"|ambient-key|eu-north-1\n", stdout.String())
	assert.Empty(t, stderr.String())
}

func TestIntegration_FetchWithIsolatedAssumeRoleProfile(t *testing.T) {
	ctx := context.Background()
	cfg := testLS.MustAWSConfig(t, ctx)
	endpoint := testLS.MustEndpoint(t, ctx)
	seedParameter(t, ctx, awsssm.NewFromConfig(cfg), "/isolated-assume-role/value", "assumed")

	configJSON := `{"secrets":{"VALUE":{"source":"aws_ssm","ref":"/isolated-assume-role/value"}}}`
	cmd := exec.Command(testBinary, "fetch", "--config", configJSON)
	cmd.Env = isolatedAWSEnv(t, writeIntegrationAssumeRoleAWSProfile(t, endpoint),
		"AWS_ENDPOINT_URL_SSM="+unreachableEndpoint,
		"AWS_ENDPOINT_URL_STS="+unreachableEndpoint,
		"SECRET_INJECTOR_AWS_PROFILE=injector",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	require.NoError(t, err, "fetch failed: stderr=%s", stderr.String())
	assert.Equal(t, "VALUE=assumed\n", stdout.String())
	assert.Empty(t, stderr.String())
}

func TestIntegration_AWSProfileWithoutRegionFailsClearly(t *testing.T) {
	profilePath := testutil.WriteSharedConfig(t, `[profile injector]
aws_access_key_id = profile-key
aws_secret_access_key = profile-secret
`)

	configJSON := `{"secrets":{"VALUE":{"source":"aws_ssm","ref":"/value"}}}`
	cmd := exec.Command(testBinary, "fetch", "--aws-profile", "injector", "--config", configJSON)
	cmd.Env = isolatedAWSEnv(t, profilePath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()

	require.Error(t, err)
	assert.Contains(t, stderr.String(), "AWS region is required: selected AWS profile has no region")
}

// A credential_process helper prints the secret access key on stdout. When the
// SDK cannot use that output it quotes all of it in its error, which must not
// reach the terminal or a log.
func TestIntegration_CredentialProcessOutputIsNotPrinted(t *testing.T) {
	const marker = "HELPER-SECRET-MARKER"
	helper := filepath.Join(t.TempDir(), "helper.sh")
	script := "#!/bin/sh\nprintf '%s' '{\"Version\":1,\"AccessKeyId\":\"AKIAEXAMPLE\",\"SecretAccessKey\":\"" + marker + "\",\"Expiration\":\"not-a-time\"}'\n"
	require.NoError(t, os.WriteFile(helper, []byte(script), 0o700))
	profilePath := testutil.WriteSharedConfig(t, fmt.Sprintf(`[profile injector]
region = us-east-1
endpoint_url = %s
credential_process = %s
`, unreachableEndpoint, helper))

	for _, source := range []string{"aws_ssm", "aws_secretsmanager"} {
		configJSON := fmt.Sprintf(`{"secrets":{"VALUE":{"source":%q,"ref":"/credential-process/value"}}}`, source)

		stdout, stderr, err := runBinary(t, isolatedAWSEnv(t, profilePath), "fetch", "--aws-profile", "injector", "--config", configJSON)

		require.Error(t, err, source)
		assert.Contains(t, stderr, "credential_process", source)
		assert.NotContains(t, stderr, marker, source)
		assert.Empty(t, stdout, source)
	}
}

// The instance metadata service answers with the credentials of the instance's
// role, and the SDK quotes what it answered in its errors. That must not reach
// the terminal or a log.
func TestIntegration_InstanceMetadataResponseIsNotPrinted(t *testing.T) {
	const marker = "INSTANCE-SECRET-MARKER"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			_, _ = w.Write([]byte("token"))
		case strings.HasSuffix(r.URL.Path, "/security-credentials/"):
			_, _ = w.Write([]byte("role"))
		default:
			_, _ = w.Write([]byte(`{"Code":"Failed","Message":"` + marker + `"}`))
		}
	}))
	defer server.Close()

	for _, source := range []string{"aws_ssm", "aws_secretsmanager"} {
		t.Run(source, func(t *testing.T) {
			// No static credentials and no profile, so the service is the only
			// source of credentials.
			env := []string{
				"AWS_REGION=us-east-1",
				"AWS_ENDPOINT_URL=" + unreachableEndpoint,
				"AWS_CONFIG_FILE=" + filepath.Join(t.TempDir(), "config"),
				"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(t.TempDir(), "credentials"),
				"AWS_EC2_METADATA_SERVICE_ENDPOINT=" + server.URL,
				"PATH=/usr/bin:/bin",
			}
			configJSON := fmt.Sprintf(`{"secrets":{"VALUE":{"source":%q,"ref":"/instance-metadata/value"}}}`, source)

			stdout, stderr, err := runBinary(t, env, "fetch", "--config", configJSON)

			require.Error(t, err)
			assert.Contains(t, stderr, "could not get AWS credentials")
			assert.NotContains(t, stderr, marker)
			assert.Empty(t, stdout)
		})
	}
}

// The container credentials endpoint is where the credentials come from, and
// its URL can carry a token. The SDK quotes the endpoint's answer in its errors
// and the URL when it cannot parse it; neither may reach the terminal or a log.
func TestIntegration_ContainerCredentialsEndpointIsNotQuoted(t *testing.T) {
	const marker = "ENDPOINT-SECRET-MARKER"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("denied " + marker))
	}))
	defer server.Close()

	tests := []struct {
		name string
		uri  string
		want string
	}{
		{name: "error response", uri: server.URL + "/" + marker + "?token=" + marker, want: "HTTP status 403"},
		{name: "invalid URL", uri: "http://127.0.0.1:not-a-port/" + marker + "?token=" + marker, want: "not valid"},
	}

	for _, tt := range tests {
		for _, source := range []string{"aws_ssm", "aws_secretsmanager"} {
			t.Run(tt.name+"/"+source, func(t *testing.T) {
				// No static credentials and no profile, so the endpoint is the
				// only source of credentials.
				env := []string{
					"AWS_REGION=us-east-1",
					"AWS_ENDPOINT_URL=" + unreachableEndpoint,
					"AWS_CONFIG_FILE=" + filepath.Join(t.TempDir(), "config"),
					"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(t.TempDir(), "credentials"),
					"AWS_EC2_METADATA_DISABLED=true",
					"AWS_CONTAINER_CREDENTIALS_FULL_URI=" + tt.uri,
					"PATH=/usr/bin:/bin",
				}
				configJSON := fmt.Sprintf(`{"secrets":{"VALUE":{"source":%q,"ref":"/container-credentials/value"}}}`, source)

				stdout, stderr, err := runBinary(t, env, "fetch", "--config", configJSON)

				require.Error(t, err)
				assert.Contains(t, stderr, tt.want)
				assert.Contains(t, stderr, "AWS_CONTAINER_CREDENTIALS_FULL_URI")
				assert.NotContains(t, stderr, marker)
				assert.Empty(t, stdout)
			})
		}
	}
}

func TestIntegration_ExecWithSSM(t *testing.T) {
	ctx := context.Background()
	client := awsssm.NewFromConfig(testLS.MustAWSConfig(t, ctx))
	seedParameter(t, ctx, client, "/exec-test/db-password", "secret123")
	seedParameter(t, ctx, client, "/exec-test/api-key", "key456")

	configJSON := `{"secrets":{"DB_PASSWORD":{"source":"aws_ssm","ref":"/exec-test/db-password"},"API_KEY":{"source":"aws_ssm","ref":"/exec-test/api-key"}}}`

	stdout, stderr, err := runBinary(t, localstackEnv(t),
		"exec", "--config", configJSON, "--", "sh", "-c", "echo $DB_PASSWORD:$API_KEY")

	require.NoError(t, err, "exec failed: stderr=%s", stderr)
	assert.Equal(t, "secret123:key456\n", stdout)
}

func TestIntegration_ExecInheritsAndOverrides(t *testing.T) {
	ctx := context.Background()
	client := awsssm.NewFromConfig(testLS.MustAWSConfig(t, ctx))
	seedParameter(t, ctx, client, "/exec-test/override", "from-ssm")

	configJSON := `{"secrets":{"OVERRIDE_VAR":{"source":"aws_ssm","ref":"/exec-test/override"}}}`

	// The resolved value replaces OVERRIDE_VAR; INHERITED_VAR passes through.
	env := localstackEnv(t, "OVERRIDE_VAR=original-value", "INHERITED_VAR=kept")
	stdout, stderr, err := runBinary(t, env,
		"exec", "--config", configJSON, "--", "sh", "-c", "echo $OVERRIDE_VAR:$INHERITED_VAR")

	require.NoError(t, err, "exec failed: stderr=%s", stderr)
	assert.Equal(t, "from-ssm:kept\n", stdout)
}

func TestIntegration_ExecWithMissingParameter(t *testing.T) {
	configJSON := `{"secrets":{"MISSING":{"source":"aws_ssm","ref":"/nonexistent/param"}}}`

	_, stderr, err := runBinary(t, localstackEnv(t),
		"exec", "--config", configJSON, "--", "echo", "should-not-print")

	require.Error(t, err, "should fail with missing parameter")
	assert.Contains(t, stderr, "missing required secrets")
}

func TestIntegration_ValidateWithTemplateRefs(t *testing.T) {
	configJSON := `{"secrets":{"DB_PASSWORD":{"source":"aws_ssm","ref":"/validate-test/{{.STAGE}}/db-password"}}}`

	stdout, stderr, err := runBinary(t, nil,
		"validate", "--config", configJSON, "--var", "STAGE=prod", "--debug")

	require.NoError(t, err, "validate failed: stderr=%s", stderr)
	assert.Contains(t, stdout, `"ref": "/validate-test/prod/db-password"`)
	assert.Empty(t, stderr)
}

func TestIntegration_ValidateWithTemplateRefsMissingVar(t *testing.T) {
	configJSON := `{"secrets":{"DB_PASSWORD":{"source":"aws_ssm","ref":"/validate-test/{{.STAGE}}/db-password"}}}`

	_, stderr, err := runBinary(t, nil, "validate", "--config", configJSON)

	require.Error(t, err, "validate should fail when required template var is missing")
	assert.Contains(t, stderr, `map has no entry for key "STAGE"`)
}

func TestIntegration_FetchWithTemplateRefs(t *testing.T) {
	ctx := context.Background()
	client := awsssm.NewFromConfig(testLS.MustAWSConfig(t, ctx))
	seedParameter(t, ctx, client, "/fetch-test/prod/db-password", "fetch-secret")

	configJSON := `{"secrets":{"DB_PASSWORD":{"source":"aws_ssm","ref":"/fetch-test/{{.STAGE}}/db-password"}}}`

	stdout, stderr, err := runBinary(t, localstackEnv(t),
		"fetch", "--config", configJSON, "--var", "STAGE=prod")

	require.NoError(t, err, "fetch failed: stderr=%s", stderr)
	assert.Equal(t, "DB_PASSWORD=fetch-secret\n", stdout)
	assert.Empty(t, stderr)
}

// An optional entry whose ref does not exist is left out with a warning on
// stderr; the command still succeeds and prints the rest.
func TestIntegration_FetchWarnsAboutMissingOptionalSecret(t *testing.T) {
	ctx := context.Background()
	client := awsssm.NewFromConfig(testLS.MustAWSConfig(t, ctx))
	seedParameter(t, ctx, client, "/fetch-optional/present", "present-value")

	configJSON := `{"secrets":{"PRESENT":{"source":"aws_ssm","ref":"/fetch-optional/present"},"ABSENT":{"source":"aws_ssm","ref":"/fetch-optional/absent","optional":true}}}`

	stdout, stderr, err := runBinary(t, localstackEnv(t), "fetch", "--config", configJSON)

	require.NoError(t, err, "fetch failed: stderr=%s", stderr)
	assert.Equal(t, "PRESENT=present-value\n", stdout)
	assert.Equal(t, "warning: optional secret not found for env \"ABSENT\" (source \"aws_ssm\", ref \"/fetch-optional/absent\")\n", stderr)
}

func TestIntegration_FetchWithSecretsManager(t *testing.T) {
	ctx := context.Background()
	client := awssecretsmanager.NewFromConfig(testLS.MustAWSConfig(t, ctx))
	_, err := client.CreateSecret(ctx, &awssecretsmanager.CreateSecretInput{
		Name:         aws.String("fetch-sm-api-key"),
		SecretString: aws.String("sm-secret"),
	})
	require.NoError(t, err)

	configJSON := `{"secrets":{"API_KEY":{"source":"aws_secretsmanager","ref":"fetch-sm-api-key"}}}`

	stdout, stderr, err := runBinary(t, localstackEnv(t), "fetch", "--config", configJSON)

	require.NoError(t, err, "fetch failed: stderr=%s", stderr)
	assert.Equal(t, "API_KEY=sm-secret\n", stdout)
	assert.Empty(t, stderr)
}

func TestIntegration_FetchWithMixedAWSBackends(t *testing.T) {
	ctx := context.Background()
	cfg := testLS.MustAWSConfig(t, ctx)
	seedParameter(t, ctx, awsssm.NewFromConfig(cfg), "/fetch-mixed/db-password", "ssm-secret")
	_, err := awssecretsmanager.NewFromConfig(cfg).CreateSecret(ctx, &awssecretsmanager.CreateSecretInput{
		Name:         aws.String("fetch-mixed-api-key"),
		SecretString: aws.String("sm-secret"),
	})
	require.NoError(t, err)

	configJSON := `{"secrets":{"DB_PASSWORD":{"source":"aws_ssm","ref":"/fetch-mixed/db-password"},"API_KEY":{"source":"aws_secretsmanager","ref":"fetch-mixed-api-key"}}}`

	stdout, stderr, err := runBinary(t, localstackEnv(t), "fetch", "--config", configJSON)

	require.NoError(t, err, "fetch failed: stderr=%s", stderr)
	assert.Equal(t, "API_KEY=sm-secret\nDB_PASSWORD=ssm-secret\n", stdout)
	assert.Empty(t, stderr)
}

func TestIntegration_ExecWithTemplateRefs(t *testing.T) {
	ctx := context.Background()
	client := awsssm.NewFromConfig(testLS.MustAWSConfig(t, ctx))
	seedParameter(t, ctx, client, "/exec-template/prod/api-key", "exec-secret")

	configJSON := `{"secrets":{"API_KEY":{"source":"aws_ssm","ref":"/exec-template/{{.STAGE}}/api-key"}}}`

	stdout, stderr, err := runBinary(t, localstackEnv(t),
		"exec", "--config", configJSON, "--var", "STAGE=prod", "--", "sh", "-c", "echo $API_KEY")

	require.NoError(t, err, "exec failed: stderr=%s", stderr)
	assert.Equal(t, "exec-secret\n", stdout)
	assert.Empty(t, stderr)
}

// Validation now runs through the registry, so the CLI must accept every
// registered backend and reject anything else with the registry's own list.
// Resolution never happens, so no backend credentials are involved.
func TestIntegration_ValidateAcceptsEveryRegisteredBackend(t *testing.T) {
	entries := make([]string, 0, len(variantSources))
	for i, source := range variantSources {
		entries = append(entries, fmt.Sprintf(`"SECRET_%d":{"source":%q,"ref":"validate-ref"}`, i, source))
	}
	configJSON := `{"secrets":{` + strings.Join(entries, ",") + `}}`

	_, stderr, err := runBinary(t, nil, "validate", "--config", configJSON)

	require.NoError(t, err, "validate failed: stderr=%s", stderr)
}

func TestIntegration_ValidateRejectsUnknownBackend(t *testing.T) {
	configJSON := `{"secrets":{"NOPE":{"source":"vault","ref":"secret/data/app"}}}`

	_, stderr, err := runBinary(t, nil, "validate", "--config", configJSON)

	require.Error(t, err, "validate should reject an unregistered source")
	// The registry writes this message, so it fails if validation stops
	// consulting the registry.
	assert.Contains(t, stderr,
		`unknown source "vault": supported sources are '`+strings.Join(variantSources, "', '")+`'`,
		"the message should list exactly what this variant registers")
}
