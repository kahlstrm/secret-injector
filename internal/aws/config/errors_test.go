package config

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kahlstrm/secret-injector/internal/testutil"
)

// signedRequestError makes a request that needs cfg's credentials, through a
// client set up the way the resolvers set up theirs, and returns its error. The
// endpoint refuses connections, so nothing leaves the machine.
func signedRequestError(t *testing.T, cfg aws.Config) error {
	t.Helper()

	client := sts.NewFromConfig(cfg, func(options *sts.Options) {
		options.BaseEndpoint = aws.String("http://127.0.0.1:1")
		options.APIOptions = append(options.APIOptions, RedactCredentialErrors)
	})
	_, err := client.GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{})
	require.Error(t, err)
	return err
}

// A helper that prints credentials the SDK cannot parse gets its whole output
// quoted in the SDK's error. The helper here is a real process run by the real
// credential chain.
func TestRedactCredentialErrors_DropsCredentialProcessOutput(t *testing.T) {
	const marker = "HELPER-SECRET-MARKER"
	helper := filepath.Join(t.TempDir(), "helper.sh")
	script := "#!/bin/sh\nprintf '%s' '{\"Version\":1,\"AccessKeyId\":\"AKIAEXAMPLE\",\"SecretAccessKey\":\"" + marker + "\",\"Expiration\":\"not-a-time\"}'\n"
	require.NoError(t, os.WriteFile(helper, []byte(script), 0o700))
	testutil.UseSharedConfig(t, "[profile helper]\nregion = us-east-1\ncredential_process = "+helper+"\n")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	cfg, err := Load(context.Background(), Options{Profile: "helper"})
	require.NoError(t, err)
	_, err = cfg.Credentials.Retrieve(context.Background())
	require.ErrorContains(t, err, marker, "the SDK is expected to quote the helper's output")

	err = signedRequestError(t, cfg)

	assert.NotContains(t, err.Error(), marker)
	assert.Contains(t, err.Error(), "could not get AWS credentials")
	assert.Contains(t, err.Error(), "credential_process")
	var processErr *processcreds.ProviderError
	assert.ErrorAs(t, err, &processErr, "the SDK's error stays reachable")
}

// instanceCredentialOptions are the two ways Load reaches the instance metadata
// service: the default chain, and a profile that names it as the source of the
// credentials for a role.
var instanceCredentialOptions = map[string]Options{
	"default chain": {Region: "us-east-1"},
	"profile":       {Profile: "instance"},
}

// useInstanceCredentials leaves the instance metadata service at endpoint as
// the only source of credentials.
func useInstanceCredentials(t *testing.T, endpoint string) {
	t.Helper()

	testutil.UseSharedConfig(t, "[profile instance]\nregion = us-east-1\ncredential_source = Ec2InstanceMetadata\nrole_arn = arn:aws:iam::000000000000:role/example\n")
	for _, name := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_PROFILE", "AWS_EC2_METADATA_DISABLED",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", endpoint)
}

// The instance metadata service answers with the credentials of the instance's
// role, and the SDK's errors quote what it answered. The service here is a real
// server behind the real credential chain.
func TestRedactCredentialErrors_DropsInstanceMetadataResponse(t *testing.T) {
	const marker = "INSTANCE-SECRET-MARKER"
	const rolesPath = "/latest/meta-data/iam/security-credentials/"
	tests := []struct {
		name        string
		credentials string
	}{
		{
			name:        "credentials answer that is not a success",
			credentials: `{"Code":"` + marker + `","Message":"` + marker + `"}`,
		},
		{
			name:        "credentials that cannot be decoded",
			credentials: `{"Code":"Success","AccessKeyId":"AKIAEXAMPLE","SecretAccessKey":"example","Expiration":"` + marker + `"}`,
		},
	}

	for _, tt := range tests {
		for name, options := range instanceCredentialOptions {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodPut:
						_, _ = w.Write([]byte("token"))
					case r.URL.Path == rolesPath:
						_, _ = w.Write([]byte("role"))
					default:
						_, _ = w.Write([]byte(tt.credentials))
					}
				}))
				defer server.Close()
				useInstanceCredentials(t, server.URL)

				cfg, err := Load(context.Background(), options)
				require.NoError(t, err)
				_, err = cfg.Credentials.Retrieve(context.Background())
				require.ErrorContains(t, err, marker, "the SDK is expected to quote the response")

				err = signedRequestError(t, cfg)

				assert.NotContains(t, err.Error(), marker)
				assert.Contains(t, err.Error(), "could not get AWS credentials")
			})
		}
	}
}

// A request the service refuses or that cannot be sent is named with its
// status and nothing else: the SDK's error for one that cannot be sent quotes
// its URL.
func TestRedactCredentialErrors_NamesFailedInstanceMetadataRequest(t *testing.T) {
	t.Run("error response", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		defer server.Close()
		useInstanceCredentials(t, server.URL)

		cfg, err := Load(context.Background(), Options{Region: "us-east-1"})
		require.NoError(t, err)
		err = signedRequestError(t, cfg)

		assert.Contains(t, err.Error(), "could not get AWS credentials: the ec2imds GetMetadata request was answered with HTTP status 404")
	})

	t.Run("request that cannot be sent", func(t *testing.T) {
		const marker = "INSTANCE-SECRET-MARKER"
		refused := errors.New("connection refused")
		sdkErr := fmt.Errorf("no EC2 IMDS role found, %w", &smithy.OperationError{
			ServiceID:     "ec2imds",
			OperationName: "GetMetadata",
			Err:           &smithyhttp.RequestSendError{Err: &url.Error{Op: "Get", URL: "http://" + marker + "/latest", Err: refused}},
		})
		require.ErrorContains(t, sdkErr, marker)

		err := &credentialsError{err: sdkErr}

		assert.NotContains(t, err.Error(), marker)
		assert.Equal(t, "could not get AWS credentials: the ec2imds GetMetadata request could not be sent", err.Error())
		assert.ErrorIs(t, err, refused)
	})
}

// A provider this package knows nothing about gets the same treatment.
func TestRedactCredentialErrors_DropsUnknownProviderError(t *testing.T) {
	const marker = "PROVIDER-SECRET-MARKER"
	cause := errors.New("response: " + marker)
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, cause
		}),
	}

	err := signedRequestError(t, cfg)

	assert.NotContains(t, err.Error(), marker)
	assert.Contains(t, err.Error(), "could not get AWS credentials: the configured credential source failed")
	assert.ErrorIs(t, err, cause, "the provider's error stays reachable")
}

// The service and operation of an error are fields any provider can fill in.
func TestRedactCredentialErrors_DropsUnknownRequestNames(t *testing.T) {
	const marker = "PROVIDER-SECRET-MARKER"
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, &smithy.OperationError{ServiceID: marker, OperationName: marker, Err: errors.New(marker)}
		}),
	}

	err := signedRequestError(t, cfg)

	assert.NotContains(t, err.Error(), marker)
	assert.Contains(t, err.Error(), "could not get AWS credentials: the configured credential source failed")
}

// Once the request has credentials, its own errors are the service's to word.
func TestRedactCredentialErrors_LeavesRequestErrorsAlone(t *testing.T) {
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "example"}, nil
		}),
		Retryer: func() aws.Retryer { return aws.NopRetryer{} },
	}

	err := signedRequestError(t, cfg)

	assert.NotContains(t, err.Error(), "could not get AWS credentials")
	assert.Contains(t, err.Error(), "127.0.0.1:1", "the request's own error is unchanged")
	var credentialsErr *credentialsError
	assert.NotErrorAs(t, err, &credentialsErr)
}

// containerCredentialOptions are the two ways Load reaches the container
// credentials endpoint: the default chain, and a profile that names it as the
// source of the credentials for a role.
var containerCredentialOptions = map[string]Options{
	"default chain": {Region: "us-east-1"},
	"profile":       {Profile: "container"},
}

// useContainerCredentials leaves the endpoint at uri as the only source of
// credentials.
func useContainerCredentials(t *testing.T, uri string) {
	t.Helper()

	testutil.UseSharedConfig(t, "[profile container]\nregion = us-east-1\ncredential_source = EcsContainer\nrole_arn = arn:aws:iam::000000000000:role/example\n")
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_PROFILE", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", uri)
}

// The endpoint is where the credentials come from, and the SDK's errors quote
// what it answered. The endpoint here is a real server behind the real
// credential chain.
func TestLoad_ContainerCredentialErrorsDoNotQuoteTheResponse(t *testing.T) {
	const marker = "ENDPOINT-SECRET-MARKER"
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		want        string
	}{
		{
			name:        "plain-text error",
			status:      http.StatusForbidden,
			contentType: "text/plain",
			body:        "denied " + marker,
			want:        "HTTP status 403",
		},
		{
			name:        "JSON error",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"code":"` + marker + `","message":"` + marker + `"}`,
			want:        "HTTP status 400",
		},
		{
			name:        "credentials that cannot be decoded",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"AccessKeyId":"AKIAEXAMPLE","SecretAccessKey":"example","Expiration":"` + marker + `"}`,
			want:        "did not return usable credentials",
		},
	}

	for _, tt := range tests {
		for name, options := range containerCredentialOptions {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", tt.contentType)
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				}))
				defer server.Close()
				useContainerCredentials(t, server.URL+"/"+marker+"?token="+marker)

				cfg, err := Load(context.Background(), options)
				require.NoError(t, err)
				_, err = cfg.Credentials.Retrieve(context.Background())

				require.Error(t, err)
				assert.NotContains(t, err.Error(), marker)
				assert.Contains(t, err.Error(), tt.want)
				assert.Contains(t, err.Error(), "AWS_CONTAINER_CREDENTIALS_FULL_URI")
				var endpointErr *containerCredentialsError
				require.ErrorAs(t, err, &endpointErr)
				assert.Contains(t, endpointErr.Unwrap().Error(), marker, "the SDK's error stays reachable")
			})
		}
	}
}

// A request that cannot be sent fails with the URL it was for.
func TestContainerCredentialsError_DropsRequestURL(t *testing.T) {
	const marker = "ENDPOINT-SECRET-MARKER"
	refused := errors.New("connection refused")
	sdkErr := &smithyhttp.RequestSendError{Err: &url.Error{Op: "Get", URL: "http://127.0.0.1:1/" + marker + "?token=" + marker, Err: refused}}
	require.ErrorContains(t, sdkErr, marker)

	err := &containerCredentialsError{err: sdkErr}

	assert.NotContains(t, err.Error(), marker)
	assert.Contains(t, err.Error(), "could not reach")
	assert.ErrorIs(t, err, refused)
}

// The SDK parses the endpoint URL while loading and quotes it when it cannot.
func TestLoad_InvalidContainerCredentialsURLIsNotQuoted(t *testing.T) {
	const marker = "ENDPOINT-SECRET-MARKER"

	for name, options := range containerCredentialOptions {
		t.Run(name, func(t *testing.T) {
			useContainerCredentials(t, "http://127.0.0.1:not-a-port/"+marker+"?token="+marker)

			_, err := Load(context.Background(), options)

			require.Error(t, err)
			assert.NotContains(t, err.Error(), marker)
			assert.Contains(t, err.Error(), "AWS_CONTAINER_CREDENTIALS_FULL_URI")
			var urlErr *url.Error
			require.ErrorAs(t, err, &urlErr, "the SDK's error stays reachable")
			assert.Contains(t, urlErr.Error(), marker)
		})
	}
}
