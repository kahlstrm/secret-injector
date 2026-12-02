package main

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

// blockingResolver answers only when its context ends, like a backend that
// never responds.
type blockingResolver struct{}

func (blockingResolver) Resolve(ctx context.Context, _ []string) (map[string]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type blockingProvider struct{}

func (blockingProvider) Source() string { return "fake" }

func (blockingProvider) Build(context.Context, loader.WarningHandler) (loader.Resolver, error) {
	return blockingResolver{}, nil
}

func runBlockedExec(ctx context.Context, t *testing.T, flags ...string) (executed int, err error) {
	t.Helper()

	child, lookupErr := os.Executable()
	require.NoError(t, lookupErr)
	execCommand := newExecCmd(
		func(*cli.Command) *loader.Registry { return loader.New(nil, blockingProvider{}) },
		func(string, []string, []string) error {
			executed++
			return nil
		},
	)

	args := append([]string{"app", "exec", "--config", `{"secrets":{"A":{"source":"fake","ref":"/blocked"}}}`}, flags...)
	root := newRootCmd(execCommand)
	root.Writer, root.ErrWriter = io.Discard, io.Discard
	err = root.Run(ctx, append(args, "--", child))
	return executed, err
}

func TestExecCmd_TimeoutStopsBlockedResolution(t *testing.T) {
	tests := []struct {
		name  string
		flags []string
		env   string
	}{
		{name: "flag", flags: []string{"--timeout", "50ms"}},
		{name: "environment variable", env: "50ms"},
		{name: "flag wins over environment variable", flags: []string{"--timeout", "50ms"}, env: "1h"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != "" {
				t.Setenv(timeoutEnv, tt.env)
			}
			// Far longer than the timeout under test, so a pass cannot come
			// from this safety net.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			executed, err := runBlockedExec(ctx, t, tt.flags...)

			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NoError(t, ctx.Err())
			assert.ErrorContains(t, err, "did not finish within the 50ms timeout")
			assert.Zero(t, executed)
		})
	}
}

// Without --timeout the command's own context is the only limit, as before.
func TestExecCmd_NoTimeoutByDefault(t *testing.T) {
	t.Setenv(timeoutEnv, "")
	require.NoError(t, os.Unsetenv(timeoutEnv))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	executed, err := runBlockedExec(ctx, t)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotContains(t, err.Error(), "timeout")
	assert.Zero(t, executed)
}

// A limit that cannot be honoured stops the run before anything is resolved or
// started, including when the configuration has nothing to resolve.
func TestExecCmd_RejectsNegativeTimeout(t *testing.T) {
	child, err := os.Executable()
	require.NoError(t, err)

	tests := []struct {
		name   string
		config string
		flags  []string
		env    string
	}{
		{name: "flag", config: `{"secrets":{"A":{"source":"fake","ref":"/blocked"}}}`, flags: []string{"--timeout=-1s"}},
		{name: "flag with nothing to resolve", config: `{"secrets":{}}`, flags: []string{"--timeout=-1s"}},
		{name: "environment variable with nothing to resolve", config: `{"secrets":{}}`, env: "-1s"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(timeoutEnv, tt.env)
			if tt.env == "" {
				require.NoError(t, os.Unsetenv(timeoutEnv))
			}
			executed := 0
			execCommand := newExecCmd(
				func(*cli.Command) *loader.Registry { return loader.New(nil, blockingProvider{}) },
				func(string, []string, []string) error {
					executed++
					return nil
				},
			)

			args := append([]string{"app", "exec", "--config", tt.config}, tt.flags...)
			root := newRootCmd(execCommand)
			root.Writer, root.ErrWriter = io.Discard, io.Discard
			err := root.Run(context.Background(), append(args, "--", child))

			require.ErrorContains(t, err, "the timeout must not be negative")
			assert.Zero(t, executed)
		})
	}
}
