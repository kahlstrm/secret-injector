package secretmanager

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	gcpauth "cloud.google.com/go/auth"
	gcpcredentials "cloud.google.com/go/auth/credentials"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/googleapis/gax-go/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type secretManagerClient interface {
	AccessSecretVersion(ctx context.Context, req *secretmanagerpb.AccessSecretVersionRequest, opts ...gax.CallOption) (*secretmanagerpb.AccessSecretVersionResponse, error)
}

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// silentLogger overrides the SDK's own logger. Left to its default, setting
// GOOGLE_SDK_GO_LOGGING_LEVEL=debug makes the client print every response body
// to stderr: the secret payloads and the access tokens that fetch them.
var silentLogger = slog.New(slog.DiscardHandler)

// ErrProjectRequired indicates a short ref was used without a configured project.
var ErrProjectRequired = errors.New("gcp project required to resolve short secret refs")

// ErrInvalidRef indicates a ref that does not name exactly one secret version.
var ErrInvalidRef = errors.New("invalid secret manager ref")

// ErrRegionalRef indicates a ref to a regional secret. Those are served only by
// their region's endpoint, which this resolver does not use: sent to the global
// endpoint, the request fails or, worse, reads as "not found" for an optional
// secret.
var ErrRegionalRef = errors.New("regional secrets are not supported")

// ErrInvalidProject indicates a configured project that is not one project ID.
var ErrInvalidProject = errors.New("invalid gcp project")

// projectSegment matches one project ID, including numeric and domain-scoped
// ("example.com:project") ones.
const projectSegment = `[A-Za-z0-9][A-Za-z0-9.:_-]*`

var projectPattern = regexp.MustCompile(`^` + projectSegment + `$`)

// resourceNamePattern matches a secret version name. Its group captures the
// location segment of a regional name.
var resourceNamePattern = regexp.MustCompile(
	`^projects/` + projectSegment + `/(locations/[A-Za-z0-9-]+/)?secrets/[A-Za-z0-9_-]+/versions/[A-Za-z0-9_-]+$`,
)

// accessTimeout bounds one secret access, retries included. It is the client's
// own default, which the client applies only to a context without a deadline:
// under a caller's overall limit, one unanswered secret would otherwise use up
// the whole of it. A variable so tests can shorten it.
var accessTimeout = 60 * time.Second

// ErrPayloadCorrupt indicates the payload failed its CRC32C integrity check.
var ErrPayloadCorrupt = errors.New("secret payload failed checksum verification")

// ErrPayloadNotEnvSafe indicates a payload cannot survive being an environment value.
var ErrPayloadNotEnvSafe = errors.New("secret payload cannot be used as an environment value")

// Resolver resolves secrets from Google Secret Manager, one request per ref:
// there is no batch access API. Its client speaks REST and so owns nothing a
// caller has to release.
type Resolver struct {
	project string

	// Deferred so a bare ref with no project reports ErrProjectRequired rather
	// than an authentication failure.
	newClient func(context.Context) (secretManagerClient, error)

	mu     sync.Mutex
	client secretManagerClient
}

func (r *Resolver) clientFor(ctx context.Context) (secretManagerClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.client != nil {
		return r.client, nil
	}
	client, err := r.newClient(ctx)
	if err != nil {
		return nil, err
	}
	r.client = client
	return client, nil
}

// Options configures Secret Manager resolution.
type Options struct {
	// Project qualifies bare secret refs. Full resource names ignore it.
	Project string
	// CredentialsFile overrides Application Default Credentials.
	CredentialsFile string
}

// NewResolverFromOptions returns a resolver that builds its client on first use,
// from Application Default Credentials or the configured credentials file.
// clientOptions are applied to the client last, so a caller can override how it
// reaches the API.
func NewResolverFromOptions(opts Options, clientOptions ...option.ClientOption) *Resolver {
	return &Resolver{
		project: opts.Project,
		newClient: func(ctx context.Context) (secretManagerClient, error) {
			clientOpts, err := baseClientOptions(opts)
			if err != nil {
				return nil, err
			}
			clientOpts = append(clientOpts, clientOptions...)

			// REST, not the default gRPC transport: same generated client and retry
			// policy, without a connection pool to own.
			client, err := secretmanager.NewRESTClient(ctx, clientOpts...)
			if err != nil {
				return nil, fmt.Errorf("create secret manager client: %w", &setupError{
					text: "no usable Application Default Credentials were found, or the client could not be built; see https://cloud.google.com/docs/authentication/external/set-up-adc",
					err:  err,
				})
			}
			return client, nil
		},
	}
}

// baseClientOptions builds the options every client is created with.
func baseClientOptions(opts Options) ([]option.ClientOption, error) {
	clientOpts := []option.ClientOption{option.WithLogger(silentLogger)}
	if opts.CredentialsFile != "" {
		// Only a service account key is accepted. Loading a file of any type,
		// as option.WithCredentialsFile and DetectOptions.CredentialsFile do, is
		// deprecated by the SDK: an external-account or impersonation
		// configuration names the URLs that tokens are requested from and
		// sent to. Those types remain available through Application Default
		// Credentials.
		creds, err := serviceAccountCredentials(opts.CredentialsFile)
		if err != nil {
			return nil, fmt.Errorf("load gcp credentials: %w", credentialsFileError(err))
		}
		clientOpts = append(clientOpts, option.WithAuthCredentials(creds))
	}
	return clientOpts, nil
}

// setupError reports a failure to load credentials or build the client in
// words chosen here. The SDK's text for these quotes fields of the credentials
// file it read. The SDK's error stays reachable through Unwrap.
type setupError struct {
	text string
	err  error
}

func (e *setupError) Error() string { return e.text }

func (e *setupError) Unwrap() error { return e.err }

// credentialsFileError says whether the file could not be read or was read and
// is not a service account key. A read failure names only the path and the
// reason, both of which the caller already knows.
func credentialsFileError(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &setupError{text: pathErr.Error(), err: err}
	}
	return &setupError{text: "the file is not a usable service account key", err: err}
}

// serviceAccountCredentials loads a service account key that authenticates with
// tokens it signs itself. The key file also names a token endpoint
// ("token_uri"), and a token exchange would post an assertion signed with the
// key to whatever URL the file gives. A self-signed token needs no exchange, so
// the file cannot choose where anything is sent. The client does the same for a
// service account key it finds through Application Default Credentials.
func serviceAccountCredentials(path string) (*gcpauth.Credentials, error) {
	return gcpcredentials.NewCredentialsFromFile(gcpcredentials.ServiceAccount, path, &gcpcredentials.DetectOptions{
		Scopes:           []string{cloudPlatformScope},
		UseSelfSignedJWT: true,
		Logger:           silentLogger,
	})
}

// Resolve accepts a full resource name ("projects/p/secrets/name/versions/1") or a
// bare name, expanded against the configured project and pinned to latest. Missing
// secrets are omitted; the registry decides whether that is fatal.
func (r *Resolver) Resolve(ctx context.Context, refs []string) (map[string]string, error) {
	unique := slices.Compact(slices.Sorted(slices.Values(refs)))

	names := make([]string, len(unique))
	for i, ref := range unique {
		name, err := r.resourceName(ref)
		if err != nil {
			return nil, err
		}
		names[i] = name
	}

	client, err := r.clientFor(ctx)
	if err != nil {
		return nil, err
	}

	values := make(map[string]string, len(unique))
	for i, ref := range unique {
		out, err := access(ctx, client, names[i])
		if err != nil {
			if status.Code(err) == codes.NotFound {
				continue
			}
			return nil, fmt.Errorf("access secret version failed for %q: %w", ref, &requestError{err: err})
		}

		value, err := payloadValue(ref, out.GetPayload())
		if err != nil {
			return nil, err
		}
		values[ref] = value
	}

	return values, nil
}

func access(ctx context.Context, client secretManagerClient, name string) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, accessTimeout)
	defer cancel()
	return client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name})
}

// requestError reports a failed request in words chosen here. The SDK's own
// error text can repeat what a server sent back: the response body of a token
// or credential exchange, the message of an error response, or the part of a
// response that failed to decode, which for this API is secret data. A status
// code says what kind of failure it was; no text a server chose is passed on.
// The SDK's error stays reachable through Unwrap for callers that inspect it.
type requestError struct {
	err error
}

func (e *requestError) Unwrap() error { return e.err }

func (e *requestError) Error() string {
	var tokenErr *gcpauth.Error
	var httpErr *googleapi.Error
	switch {
	case errors.Is(e.err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case errors.Is(e.err, context.Canceled):
		return context.Canceled.Error()
	case errors.As(e.err, &tokenErr):
		if tokenErr.Response != nil {
			return fmt.Sprintf("could not obtain an access token: the token endpoint answered HTTP %d", tokenErr.Response.StatusCode)
		}
		return "could not obtain an access token"
	}

	// An error response. Its message and details are the server's text.
	if errors.As(e.err, &httpErr) {
		if code := status.Code(e.err); code != codes.Unknown {
			return fmt.Sprintf("the service answered HTTP %d (%s)", httpErr.Code, code)
		}
		return fmt.Sprintf("the service answered HTTP %d", httpErr.Code)
	}
	if st, ok := status.FromError(e.err); ok {
		return "the service answered " + st.Code().String()
	}

	var transportErr *url.Error
	if !errors.As(e.err, &transportErr) {
		return "the response could not be read"
	}
	// The request was not answered. Network and certificate failures say why;
	// a failure to obtain credentials may quote the exchange that failed.
	var opErr *net.OpError
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	switch {
	case errors.As(transportErr.Err, &opErr):
		return "the request could not be sent: " + opErr.Error()
	case errors.As(transportErr.Err, &dnsErr):
		return "the request could not be sent: " + dnsErr.Error()
	case errors.As(transportErr.Err, &certErr):
		return "the request could not be sent: " + certErr.Error()
	default:
		return "the request could not be sent"
	}
}

func (r *Resolver) resourceName(ref string) (string, error) {
	name := ref
	if !strings.HasPrefix(name, "projects/") {
		if r.project == "" {
			return "", fmt.Errorf("%w: %q", ErrProjectRequired, ref)
		}
		// Checked on its own so the error blames the project, not the ref.
		if !projectPattern.MatchString(r.project) {
			return "", fmt.Errorf("%w: %q", ErrInvalidProject, r.project)
		}
		name = fmt.Sprintf("projects/%s/secrets/%s", r.project, name)
	}
	if !strings.Contains(name, "/versions/") {
		name += "/versions/latest"
	}
	// The name becomes part of a request path. Anything but one well-formed
	// secret version, such as a ".." segment or an extra path element from a
	// substituted ref variable, could address a different resource.
	match := resourceNamePattern.FindStringSubmatch(name)
	if match == nil {
		return "", fmt.Errorf("%w: %q", ErrInvalidRef, ref)
	}
	if match[1] != "" {
		return "", fmt.Errorf("%w: %q", ErrRegionalRef, ref)
	}
	return name, nil
}

func payloadValue(ref string, payload *secretmanagerpb.SecretPayload) (string, error) {
	if payload == nil {
		return "", fmt.Errorf("secret %q returned no payload", ref)
	}
	data := payload.GetData()
	if payload.DataCrc32C != nil {
		// Compared as int64: narrowing to uint32 would truncate real+2^32 into a match.
		got := int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
		if payload.GetDataCrc32C() != got {
			return "", fmt.Errorf("%w: %s", ErrPayloadCorrupt, ref)
		}
	}

	// A NUL makes syscall.Exec fail with EINVAL; invalid UTF-8 becomes U+FFFD in
	// fetch --format=json.
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%w: %s contains a NUL byte", ErrPayloadNotEnvSafe, ref)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%w: %s is not valid UTF-8", ErrPayloadNotEnvSafe, ref)
	}
	return string(data), nil
}
