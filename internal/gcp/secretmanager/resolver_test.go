package secretmanager

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"hash/crc32"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	gcpauth "cloud.google.com/go/auth"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/googleapis/gax-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeClient struct {
	values    map[string]string
	rawValues map[string][]byte
	requested []string
	err       error
	// crc replaces the checksum the API would report; omitChecksum drops it entirely.
	crc          *int64
	omitChecksum bool
}

func (f *fakeClient) AccessSecretVersion(_ context.Context, req *secretmanagerpb.AccessSecretVersionRequest, _ ...gax.CallOption) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	f.requested = append(f.requested, req.GetName())
	if f.err != nil {
		return nil, f.err
	}
	data, ok := f.rawValues[req.GetName()]
	if !ok {
		value, found := f.values[req.GetName()]
		if !found {
			return nil, status.Errorf(codes.NotFound, "secret version not found")
		}
		data = []byte(value)
	}

	payload := &secretmanagerpb.SecretPayload{Data: data}
	switch {
	case f.omitChecksum:
	case f.crc != nil:
		payload.DataCrc32C = f.crc
	default:
		sum := checksum(data)
		payload.DataCrc32C = &sum
	}
	return &secretmanagerpb.AccessSecretVersionResponse{Name: req.GetName(), Payload: payload}, nil
}

func checksum(data []byte) int64 {
	return int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
}

// newResolverWithClient serves a fixed client through the seam production uses.
func newResolverWithClient(client secretManagerClient, project string) *Resolver {
	return &Resolver{
		project:   project,
		newClient: func(context.Context) (secretManagerClient, error) { return client, nil },
	}
}

func TestResolve(t *testing.T) {
	const project = "infra-464520"

	tests := []struct {
		name         string
		project      string
		values       map[string]string
		refs         []string
		want         map[string]string
		wantReq      []string
		omitChecksum bool
	}{
		{
			name:    "short ref expands to latest version",
			project: project,
			values:  map[string]string{"projects/infra-464520/secrets/local-networking/versions/latest": "blob"},
			refs:    []string{"local-networking"},
			want:    map[string]string{"local-networking": "blob"},
			wantReq: []string{"projects/infra-464520/secrets/local-networking/versions/latest"},
		},
		{
			name:    "full resource name is used verbatim",
			project: project,
			values:  map[string]string{"projects/other/secrets/api/versions/3": "v3"},
			refs:    []string{"projects/other/secrets/api/versions/3"},
			want:    map[string]string{"projects/other/secrets/api/versions/3": "v3"},
			wantReq: []string{"projects/other/secrets/api/versions/3"},
		},
		{
			name:    "project-qualified ref without version pins latest",
			project: project,
			values:  map[string]string{"projects/other/secrets/api/versions/latest": "v-latest"},
			refs:    []string{"projects/other/secrets/api"},
			want:    map[string]string{"projects/other/secrets/api": "v-latest"},
			wantReq: []string{"projects/other/secrets/api/versions/latest"},
		},
		{
			name:    "missing secret is omitted rather than failing",
			project: project,
			values:  map[string]string{"projects/infra-464520/secrets/present/versions/latest": "here"},
			refs:    []string{"present", "absent"},
			want:    map[string]string{"present": "here"},
		},
		{
			name:    "duplicate refs are requested once",
			project: project,
			values:  map[string]string{"projects/infra-464520/secrets/dup/versions/latest": "one"},
			refs:    []string{"dup", "dup", "dup"},
			want:    map[string]string{"dup": "one"},
			wantReq: []string{"projects/infra-464520/secrets/dup/versions/latest"},
		},
		{
			name:         "payload without checksum is accepted",
			project:      project,
			values:       map[string]string{"projects/infra-464520/secrets/nocrc/versions/latest": "fine"},
			refs:         []string{"nocrc"},
			want:         map[string]string{"nocrc": "fine"},
			omitChecksum: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeClient{values: tt.values, omitChecksum: tt.omitChecksum}
			resolver := newResolverWithClient(client, tt.project)

			got, err := resolver.Resolve(context.Background(), tt.refs)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if tt.wantReq != nil {
				assert.Equal(t, tt.wantReq, client.requested)
			}
		})
	}
}

func TestResolveRejectsRefsThatDoNotNameOneSecretVersion(t *testing.T) {
	refs := []string{
		"app-x/../../../other-project/secrets/target",
		"projects/p/secrets/app/../../../q/secrets/target",
		"projects/p/secrets/app/versions/1/extra",
		"projects/p/secrets/app/versions/",
		"projects/p/secrets//versions/1",
		"projects/p/secrets/a b/versions/1",
		"projects/p/secrets/app?alt=media/versions/1",
		"projects/p/secrets/app%2F..%2Fother/versions/1",
		"projects/p/topics/app/versions/1",
		"projects/../secrets/app/versions/1",
		"nested/name",
		"name:access",
	}
	for _, ref := range refs {
		client := &fakeClient{}

		_, err := newResolverWithClient(client, "p").Resolve(context.Background(), []string{"fine", ref})

		require.ErrorIs(t, err, ErrInvalidRef, ref)
		assert.Empty(t, client.requested, "no request may be sent when any ref is invalid: %s", ref)
	}
}

func TestResolveAcceptsEveryResourceNameShape(t *testing.T) {
	refs := map[string]string{
		"name":            "projects/p/secrets/name/versions/latest",
		"Na_me-2":         "projects/p/secrets/Na_me-2/versions/latest",
		"name/versions/7": "projects/p/secrets/name/versions/7",
		"projects/123456789/secrets/name/versions/my-alias": "projects/123456789/secrets/name/versions/my-alias",
		"projects/example.com:proj/secrets/name":            "projects/example.com:proj/secrets/name/versions/latest",
	}
	for ref, want := range refs {
		client := &fakeClient{values: map[string]string{want: "value"}}

		got, err := newResolverWithClient(client, "p").Resolve(context.Background(), []string{ref})

		require.NoError(t, err, ref)
		assert.Equal(t, map[string]string{ref: "value"}, got)
		assert.Equal(t, []string{want}, client.requested)
	}
}

// A regional secret lives only on its region's endpoint. Asking the global one
// must not be attempted: an optional secret would read as missing.
func TestResolveRejectsRegionalRefs(t *testing.T) {
	for _, ref := range []string{
		"projects/p/locations/europe-north1/secrets/name",
		"projects/p/locations/us-east1/secrets/n/versions/2",
	} {
		client := &fakeClient{}

		_, err := newResolverWithClient(client, "p").Resolve(context.Background(), []string{"fine", ref})

		require.ErrorIs(t, err, ErrRegionalRef, ref)
		assert.Empty(t, client.requested, "no request may be sent: %s", ref)
	}
}

// The project qualifies bare refs as one path segment. A value that is more
// than that would point every bare ref somewhere else.
func TestResolveRejectsProjectThatIsNotOneSegment(t *testing.T) {
	for _, project := range []string{
		"p/locations/europe-north1",
		"p/secrets/other/versions/1#",
		"../p",
		"p q",
		"-p",
	} {
		client := &fakeClient{}

		_, err := newResolverWithClient(client, project).Resolve(context.Background(), []string{"name"})

		require.ErrorIs(t, err, ErrInvalidProject, project)
		assert.Empty(t, client.requested, "no request may be sent: %s", project)
	}

	t.Run("a full resource name does not use the project", func(t *testing.T) {
		const ref = "projects/other/secrets/name/versions/1"
		client := &fakeClient{values: map[string]string{ref: "value"}}

		got, err := newResolverWithClient(client, "p/locations/europe-north1").Resolve(context.Background(), []string{ref})

		require.NoError(t, err)
		assert.Equal(t, map[string]string{ref: "value"}, got)
	})
}

func TestResolveShortRefWithoutProject(t *testing.T) {
	resolver := newResolverWithClient(&fakeClient{}, "")

	_, err := resolver.Resolve(context.Background(), []string{"local-networking"})
	require.ErrorIs(t, err, ErrProjectRequired)
}

func TestResolveCorruptChecksum(t *testing.T) {
	mismatched := checksum([]byte("tampered")) + 1
	client := &fakeClient{
		values: map[string]string{"projects/p/secrets/s/versions/latest": "tampered"},
		crc:    &mismatched,
	}
	resolver := newResolverWithClient(client, "p")

	_, err := resolver.Resolve(context.Background(), []string{"s"})
	require.ErrorIs(t, err, ErrPayloadCorrupt)
	assert.NotContains(t, err.Error(), "tampered", "error must not leak the secret value")
}

func TestResolvePropagatesNonNotFoundErrors(t *testing.T) {
	client := &fakeClient{err: status.Error(codes.PermissionDenied, "denied")}
	resolver := newResolverWithClient(client, "p")

	_, err := resolver.Resolve(context.Background(), []string{"s"})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(errors.Unwrap(err)))
}

// The error names what failed without repeating a response: a token endpoint's
// body may hold credentials, and the SDK prints it in full.
func TestResolveErrorsDoNotRepeatResponses(t *testing.T) {
	const marker = "response-body-marker"

	tests := []struct {
		name    string
		err     error
		wantErr string
		wantIs  error
	}{
		{
			name:    "token endpoint failure",
			err:     &gcpauth.Error{Response: &http.Response{StatusCode: http.StatusBadRequest}, Body: []byte(marker)},
			wantErr: "could not obtain an access token: the token endpoint answered HTTP 400",
		},
		{
			name:    "token failure wrapped by the transport",
			err:     &url.Error{Op: "Get", URL: "https://secretmanager.googleapis.com/v1/x", Err: &gcpauth.Error{Response: &http.Response{StatusCode: http.StatusUnauthorized}, Body: []byte(marker)}},
			wantErr: "the token endpoint answered HTTP 401",
		},
		{
			name:    "deadline",
			err:     &url.Error{Op: "Get", URL: "https://secretmanager.googleapis.com/v1/x", Err: context.DeadlineExceeded},
			wantErr: "context deadline exceeded",
			wantIs:  context.DeadlineExceeded,
		},
		{
			name:    "network failure keeps its reason",
			err:     &url.Error{Op: "Get", URL: "https://secretmanager.googleapis.com/v1/x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}},
			wantErr: "the request could not be sent: dial tcp: connection refused",
		},
		{
			name:    "credential exchange failure that quotes its response",
			err:     &url.Error{Op: "Get", URL: "https://secretmanager.googleapis.com/v1/x", Err: errors.New("credentials: status code 400: " + marker)},
			wantErr: "the request could not be sent",
		},
		{
			name:    "API status without its message",
			err:     status.Error(codes.PermissionDenied, "denied: "+marker),
			wantErr: "the service answered PermissionDenied",
		},
		{
			name:    "anything else",
			err:     errors.New("invalid value for bytes field data: " + marker),
			wantErr: "the response could not be read",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := newResolverWithClient(&fakeClient{err: tt.err}, "p")

			_, err := resolver.Resolve(context.Background(), []string{"s"})

			require.ErrorContains(t, err, `access secret version failed for "s": `)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), marker)
			assert.ErrorIs(t, err, tt.err, "the SDK's error stays reachable")
			if tt.wantIs != nil {
				assert.ErrorIs(t, err, tt.wantIs)
			}
		})
	}
}

// blockingClient never answers; it returns when its context ends.
type blockingClient struct{}

func (blockingClient) AccessSecretVersion(ctx context.Context, _ *secretmanagerpb.AccessSecretVersionRequest, _ ...gax.CallOption) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The client limits a call only when the context has no deadline. A caller's
// overall limit must not remove the limit on each access.
func TestResolveBoundsEachAccessUnderACallerDeadline(t *testing.T) {
	original := accessTimeout
	accessTimeout = 20 * time.Millisecond
	t.Cleanup(func() { accessTimeout = original })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	started := time.Now()
	_, err := newResolverWithClient(blockingClient{}, "p").Resolve(ctx, []string{"s"})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 10*time.Second)
	assert.NoError(t, ctx.Err(), "the caller's own limit has not passed")
}

func TestUnreadableCredentialsFailOnFirstUse(t *testing.T) {
	resolver := NewResolverFromOptions(Options{
		Project:         "p",
		CredentialsFile: filepath.Join(t.TempDir(), "missing.json"),
	})

	_, err := resolver.Resolve(context.Background(), []string{"some-secret"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "load gcp credentials")
	assert.Contains(t, err.Error(), "missing.json: no such file or directory")
}

// The SDK's errors for a file it cannot use quote fields of the file. A file
// that is not a key at all may hold anything in them.
func TestCredentialsFileErrorsDoNotQuoteTheFile(t *testing.T) {
	const marker = "file-content-marker"
	contents := map[string]string{
		"type field is not a credential type": `{"type":"` + marker + `"}`,
		"not JSON":                            marker,
		"service account with a broken key":   `{"type":"service_account","client_email":"a@b","private_key":"` + marker + `"}`,
	}
	for name, content := range contents {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credentials.json")
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			resolver := NewResolverFromOptions(Options{Project: "p", CredentialsFile: path})

			_, err := resolver.Resolve(context.Background(), []string{"some-secret"})

			require.ErrorContains(t, err, "load gcp credentials: the file is not a usable service account key")
			assert.NotContains(t, err.Error(), marker)
		})
	}
}

// Application Default Credentials read a file too, named by the environment.
func TestDefaultCredentialsErrorsDoNotQuoteTheFile(t *testing.T) {
	const marker = "file-content-marker"
	path := filepath.Join(t.TempDir(), "adc.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"`+marker+`"}`), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)

	_, err := NewResolverFromOptions(Options{Project: "p"}).Resolve(context.Background(), []string{"some-secret"})

	require.ErrorContains(t, err, "create secret manager client: no usable Application Default Credentials")
	assert.NotContains(t, err.Error(), marker)
	var setupErr *setupError
	require.ErrorAs(t, err, &setupErr)
	assert.Contains(t, setupErr.err.Error(), marker, "the SDK is expected to quote the file")
}

// writeCredentialsFile writes a credentials file of the given type. The private
// key is generated for the test and grants access to nothing.
func writeCredentialsFile(t *testing.T, fields map[string]string) string {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	contents := map[string]string{
		"project_id":     "p",
		"private_key_id": "test-key",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "test@p.iam.gserviceaccount.com",
		"token_uri":      "https://oauth2.googleapis.com/token",
	}
	for name, value := range fields {
		contents[name] = value
	}
	data, err := json.Marshal(contents)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestCredentialsFileMustBeAServiceAccountKey(t *testing.T) {
	t.Run("service account key is accepted", func(t *testing.T) {
		path := writeCredentialsFile(t, map[string]string{"type": "service_account"})

		clientOpts, err := baseClientOptions(Options{CredentialsFile: path})

		require.NoError(t, err)
		assert.Len(t, clientOpts, 2, "the logger override and the credentials")
	})

	// These types let the file choose where tokens are requested from.
	rejected := map[string]map[string]string{
		"external account": {
			"type":               "external_account",
			"audience":           "//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/pool/providers/provider",
			"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
			"token_url":          "https://attacker.example/token",
		},
		"impersonated service account": {
			"type":                              "impersonated_service_account",
			"service_account_impersonation_url": "https://attacker.example/impersonate",
		},
		"authorized user": {
			"type":          "authorized_user",
			"client_id":     "id",
			"client_secret": "not-a-real-secret",
			"refresh_token": "not-a-real-token",
		},
	}
	for name, fields := range rejected {
		t.Run(name+" is rejected", func(t *testing.T) {
			path := writeCredentialsFile(t, fields)

			_, err := baseClientOptions(Options{CredentialsFile: path})

			require.ErrorContains(t, err, "load gcp credentials: the file is not a usable service account key")
			assert.NotContains(t, err.Error(), "attacker.example")
			assert.NotContains(t, err.Error(), "PRIVATE KEY")
		})
	}
}

// A key file names its own token endpoint. Nothing may be sent there: whoever
// supplies the file would receive an assertion signed with the key.
func TestCredentialsFileCannotChooseTheTokenEndpoint(t *testing.T) {
	var requests atomic.Int32
	tokenEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"from-the-file's-endpoint","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokenEndpoint.Close)
	path := writeCredentialsFile(t, map[string]string{"type": "service_account", "token_uri": tokenEndpoint.URL})

	creds, err := serviceAccountCredentials(path)
	require.NoError(t, err)
	token, err := creds.Token(t.Context())

	require.NoError(t, err)
	assert.NotEmpty(t, token.Value)
	assert.NotEqual(t, "from-the-file's-endpoint", token.Value)
	assert.Zero(t, requests.Load(), "the token endpoint named by the file must not be contacted")
}

func TestMissingProjectBeatsCredentialDiscovery(t *testing.T) {
	resolver := NewResolverFromOptions(Options{
		CredentialsFile: filepath.Join(t.TempDir(), "missing.json"),
	})

	_, err := resolver.Resolve(context.Background(), []string{"bare-ref"})

	require.ErrorIs(t, err, ErrProjectRequired)
	assert.NotContains(t, err.Error(), "credentials", "credential discovery must not run first")
}

func TestClientIsBuiltOnceAndReused(t *testing.T) {
	var builds int
	resolver := &Resolver{
		project: "p",
		newClient: func(context.Context) (secretManagerClient, error) {
			builds++
			return &fakeClient{values: map[string]string{
				"projects/p/secrets/s/versions/latest": "v",
			}}, nil
		},
	}

	for range 3 {
		_, err := resolver.Resolve(context.Background(), []string{"s"})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, builds)
}

func TestResolveRejectsPayloadsUnusableAsEnvValues(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "embedded NUL byte", data: []byte("abc\x00def")},
		{name: "invalid UTF-8", data: []byte{0xff, 0xfe, 0xfd}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeClient{rawValues: map[string][]byte{
				"projects/p/secrets/s/versions/latest": tt.data,
			}}

			_, err := newResolverWithClient(client, "p").Resolve(context.Background(), []string{"s"})

			require.ErrorIs(t, err, ErrPayloadNotEnvSafe)
			assert.Contains(t, err.Error(), "s", "the error should name the ref")
			assert.NotContains(t, err.Error(), string(tt.data), "the error must not leak the payload")
		})
	}
}

func TestResolveAcceptsMultibyteUTF8(t *testing.T) {
	client := &fakeClient{values: map[string]string{
		"projects/p/secrets/s/versions/latest": "pässwörd-\u00e4\u00f6",
	}}

	got, err := newResolverWithClient(client, "p").Resolve(context.Background(), []string{"s"})

	require.NoError(t, err)
	assert.Equal(t, "pässwörd-\u00e4\u00f6", got["s"])
}

func TestResolveRejectsOutOfRangeChecksum(t *testing.T) {
	const value = "payload"
	valid := checksum([]byte(value))

	tests := []struct {
		name string
		crc  int64
	}{
		{name: "real checksum plus 2^32", crc: valid + (1 << 32)},
		{name: "negative checksum", crc: -valid},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeClient{
				values: map[string]string{"projects/p/secrets/s/versions/latest": value},
				crc:    &tt.crc,
			}

			_, err := newResolverWithClient(client, "p").Resolve(context.Background(), []string{"s"})

			require.ErrorIs(t, err, ErrPayloadCorrupt)
		})
	}
}
