//go:build integration

package secretmanager

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"

	"github.com/kahlstrm/secret-injector/internal/testutil/resolvercontract"
)

// startFakeServer serves the subset of the Secret Manager REST API the resolver
// uses and returns client options that point a client at it. Google ships no
// emulator and testcontainers does not cover the service, so it runs
// in-process: real client library, real HTTP, no Docker.
func startFakeServer(t *testing.T, values map[string]string) []option.ClientOption {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/"), ":access")
		w.Header().Set("Content-Type", "application/json")

		value, ok := values[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":{"code":404,"message":"Secret Version [%s] not found.","status":"NOT_FOUND"}}`, name)
			return
		}

		sum := crc32.Checksum([]byte(value), crc32.MakeTable(crc32.Castagnoli))
		// The handler runs on the server's goroutine, where require must not be used.
		if err := json.NewEncoder(w).Encode(map[string]any{
			"name": name,
			"payload": map[string]string{
				"data":       base64.StdEncoding.EncodeToString([]byte(value)),
				"dataCrc32c": strconv.FormatUint(uint64(sum), 10),
			},
		}); err != nil {
			t.Errorf("encode fake Secret Manager response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	return []option.ClientOption{option.WithEndpoint(server.URL), option.WithoutAuthentication()}
}

func TestIntegration_SecretManagerResolverContract(t *testing.T) {
	const project = "resolver-contract"

	seeded := map[string]string{
		"resolver-contract-gsm-p1": "value-1",
		"resolver-contract-gsm-p2": "value-2",
	}

	served := make(map[string]string, len(seeded)+1)
	values := make(map[string]string, len(seeded))
	for name, value := range seeded {
		served["projects/"+project+"/secrets/"+name+"/versions/latest"] = value
		values[name] = value
	}
	// A full resource name must resolve identically to a bare ref.
	const pinnedRef = "projects/" + project + "/secrets/resolver-contract-gsm-pinned/versions/3"
	served[pinnedRef] = "value-pinned"
	values[pinnedRef] = "value-pinned"

	// The resolvers are built the way the registry builds them, so the contract
	// also covers constructing the client from options.
	fakeServer := startFakeServer(t, served)

	resolvercontract.Run(t, resolvercontract.Fixture{
		Resolve:    NewResolverFromOptions(Options{Project: project}, fakeServer...).Resolve,
		Values:     values,
		MissingRef: "resolver-contract-gsm-missing",
	})

	t.Run("rejects a bare ref when no project is configured", func(t *testing.T) {
		_, err := NewResolverFromOptions(Options{}, fakeServer...).Resolve(t.Context(), []string{"resolver-contract-gsm-p1"})

		require.ErrorIs(t, err, ErrProjectRequired)
	})

	// A ref rendered from an untrusted variable must not steer the request to
	// another resource. The name is sent as part of the request path, and how a
	// server treats ".." there is not something to depend on.
	t.Run("rejects a ref that does not name one secret version", func(t *testing.T) {
		const traversal = "resolver-contract-gsm-p1/../resolver-contract-gsm-p2"

		_, err := NewResolverFromOptions(Options{Project: project}, fakeServer...).Resolve(t.Context(), []string{traversal})

		require.ErrorIs(t, err, ErrInvalidRef)
	})

	t.Run("resolves a bare ref and its full resource name to one value", func(t *testing.T) {
		const bare = "resolver-contract-gsm-p1"
		full := "projects/" + project + "/secrets/" + bare + "/versions/latest"

		actual, err := NewResolverFromOptions(Options{Project: project}, fakeServer...).Resolve(t.Context(), []string{bare, full})

		require.NoError(t, err)
		assert.Equal(t, map[string]string{bare: seeded[bare], full: seeded[bare]}, actual)
	})
}

// The SDK enables debug logging from the environment and, at that level, prints
// response bodies. A resolver built by the production constructor must stay silent.
func TestIntegration_SecretManagerIgnoresSDKDebugLogging(t *testing.T) {
	const (
		ref   = "projects/debug-logging/secrets/payload/versions/latest"
		value = "debug-logging-secret-value"
	)
	t.Setenv("GOOGLE_SDK_GO_LOGGING_LEVEL", "debug")

	// The SDK's default logger captures os.Stderr when the client is built.
	captured, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	original := os.Stderr
	os.Stderr = captured
	t.Cleanup(func() { os.Stderr = original })

	resolver := NewResolverFromOptions(Options{}, startFakeServer(t, map[string]string{ref: value})...)

	actual, err := resolver.Resolve(t.Context(), []string{ref})
	require.NoError(t, err)
	require.Equal(t, map[string]string{ref: value}, actual)

	os.Stderr = original
	require.NoError(t, captured.Close())
	logged, err := os.ReadFile(captured.Name())
	require.NoError(t, err)
	assert.NotContains(t, string(logged), base64.StdEncoding.EncodeToString([]byte(value)))
	assert.Empty(t, string(logged))
}

// startServer runs handler and returns client options that point a client at it.
func startServer(t *testing.T, handler http.HandlerFunc) []option.ClientOption {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return []option.ClientOption{option.WithEndpoint(server.URL), option.WithoutAuthentication()}
}

// An error says what kind of failure it was, by status code, and repeats
// nothing a response held: a body that fails to decode is, for this API, secret
// data, and an error message is whatever the answering server put there.
func TestIntegration_SecretManagerErrorsDoNotRepeatResponseBodies(t *testing.T) {
	const (
		ref    = "projects/error-text/secrets/payload/versions/latest"
		marker = "response-body-marker"
	)

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{
			name:    "payload that does not decode",
			status:  http.StatusOK,
			body:    `{"name":"` + ref + `","payload":{"data":"` + marker + `!not-base64"}}`,
			wantErr: "the response could not be read",
		},
		{
			name:    "response that is not JSON",
			status:  http.StatusOK,
			body:    marker,
			wantErr: "the response could not be read",
		},
		{
			name:    "error body that is not in the API's format",
			status:  http.StatusBadGateway,
			body:    "<html>" + marker + "</html>",
			wantErr: "the service answered HTTP 502 (",
		},
		{
			name:    "API error message and details",
			status:  http.StatusForbidden,
			body:    `{"error":{"code":403,"message":"denied: ` + marker + `","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + marker + `","domain":"` + marker + `"}]}}`,
			wantErr: "the service answered HTTP 403 (PermissionDenied)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := startServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			})

			_, err := NewResolverFromOptions(Options{}, server...).Resolve(t.Context(), []string{ref})

			require.Error(t, err)
			assert.Contains(t, err.Error(), ref)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), marker)
		})
	}
}
