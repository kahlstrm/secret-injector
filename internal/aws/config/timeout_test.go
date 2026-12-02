package config

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kahlstrm/secret-injector/internal/testutil"
)

// startSilentEndpoint accepts connections and never answers them.
func startSilentEndpoint(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	return "http://" + listener.Addr().String()
}

// An endpoint that accepts a request and stays silent must fail the request
// instead of blocking it, and whatever waits on it, forever.
func TestLoad_RequestToSilentEndpointTimesOut(t *testing.T) {
	original := responseHeaderTimeout
	responseHeaderTimeout = 200 * time.Millisecond
	t.Cleanup(func() { responseHeaderTimeout = original })

	endpoint := startSilentEndpoint(t)

	tests := []struct {
		name    string
		options Options
	}{
		{name: "default chain"},
		{name: "region override", options: Options{Region: "eu-west-1"}},
		{name: "selected profile", options: Options{Profile: "injector"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testutil.UseSharedConfig(t, `[profile injector]
region = us-east-1
endpoint_url = `+endpoint+`
aws_access_key_id = profile-key
aws_secret_access_key = profile-secret
`)
			t.Setenv("AWS_ACCESS_KEY_ID", "ambient-key")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("AWS_ENDPOINT_URL", endpoint)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

			cfg, err := Load(context.Background(), tt.options)
			require.NoError(t, err)

			// The safety net: without the response timeout the call returns
			// only when this context ends.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			start := time.Now()
			_, err = awsssm.NewFromConfig(cfg, func(o *awsssm.Options) { o.RetryMaxAttempts = 1 }).
				GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/silent")})

			require.Error(t, err)
			require.NoError(t, ctx.Err(), "the request must fail on its own, before the test's deadline")
			assert.Contains(t, err.Error(), "timeout awaiting response headers")
			assert.Less(t, time.Since(start), 10*time.Second)
		})
	}
}

// startStallingEndpoint answers every request with headers and the start of a
// body, then never finishes it.
func startStallingEndpoint(t *testing.T) string {
	t.Helper()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"Parameter":`))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	return server.URL
}

// The response-header timeout is satisfied by the first byte. An answer that
// starts and then stalls must still fail on its own.
func TestLoad_RequestWithStalledResponseBodyTimesOut(t *testing.T) {
	original := attemptTimeout
	attemptTimeout = 200 * time.Millisecond
	t.Cleanup(func() { attemptTimeout = original })

	endpoint := startStallingEndpoint(t)

	tests := []struct {
		name    string
		options Options
	}{
		{name: "default chain"},
		{name: "selected profile", options: Options{Profile: "injector"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testutil.UseSharedConfig(t, `[profile injector]
region = us-east-1
endpoint_url = `+endpoint+`
aws_access_key_id = profile-key
aws_secret_access_key = profile-secret
`)
			t.Setenv("AWS_ACCESS_KEY_ID", "ambient-key")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("AWS_ENDPOINT_URL", endpoint)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

			cfg, err := Load(context.Background(), tt.options)
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			start := time.Now()
			_, err = awsssm.NewFromConfig(cfg, func(o *awsssm.Options) { o.RetryMaxAttempts = 1 }).
				GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String("/stalled")})

			require.Error(t, err)
			require.NoError(t, ctx.Err(), "the request must fail on its own, before the test's deadline")
			assert.Less(t, time.Since(start), 10*time.Second)
		})
	}
}
