package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

// execResult is what a faked exec run would have handed to the child.
type execResult struct {
	executed int
	env      map[string]string
	stderr   string
}

// runFakeExec runs `exec` under the real root command against the "fake" source
// serving remote, with the process replacement recorded instead of performed.
func runFakeExec(t *testing.T, configJSON string, remote map[string]string, flags ...string) (execResult, error) {
	t.Helper()

	// Any executable path satisfies the command lookup; the exec itself is faked.
	child, err := os.Executable()
	require.NoError(t, err)

	var result execResult
	provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}
	root := newRootCmd(newExecCmd(
		func(c *cli.Command) *loader.Registry { return loader.New(warnTo(c.Root().ErrWriter), provider) },
		func(_ string, _ []string, env []string) error {
			result.executed++
			result.env = make(map[string]string, len(env))
			for _, entry := range env {
				name, value, _ := strings.Cut(entry, "=")
				result.env[name] = value
			}
			return nil
		},
	))
	var stderr bytes.Buffer
	root.Writer, root.ErrWriter = io.Discard, &stderr

	args := append([]string{"app", "exec", "--config", configJSON}, flags...)
	runErr := root.Run(context.Background(), append(args, "--", child))
	result.stderr = stderr.String()
	return result, runErr
}

func TestCheckEnvFormat(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]string
		wantErr string
	}{
		{name: "no values", values: map[string]string{}},
		{name: "single-line values", values: map[string]string{"A": "plain", "B": "with space = and 'quotes'", "C": ""}},
		{
			name:    "line feed would add an assignment",
			values:  map[string]string{"A": "first\nINJECTED=second"},
			wantErr: "cannot print A in env format",
		},
		{
			name:    "carriage return",
			values:  map[string]string{"A": "first\rINJECTED=second"},
			wantErr: "cannot print A in env format",
		},
		{
			name:    "trailing line feed",
			values:  map[string]string{"A": "value\n"},
			wantErr: "cannot print A in env format",
		},
		{
			name:    "names every offender in order",
			values:  map[string]string{"Z": "a\nb", "OK": "fine", "B": "c\nd"},
			wantErr: "cannot print B, Z in env format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkEnvFormat(tt.values)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckEnvFormat_ErrorOmitsValues(t *testing.T) {
	err := checkEnvFormat(map[string]string{"A": "secret-first-line\nsecret-second-line"})

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-first-line")
	assert.NotContains(t, err.Error(), "secret-second-line")
}

// The check runs before the first line is written: a partial listing would look
// complete to whatever reads it.
func TestFetchCmd_EnvFormatRefusesMultiLineValue(t *testing.T) {
	const configJSON = `{"secrets":{` +
		`"A_PLAIN":{"source":"fake","ref":"/remote/plain"},` +
		`"B_MULTI":{"source":"fake","ref":"/remote/multi"}}}`
	remote := map[string]string{"/remote/plain": "one", "/remote/multi": "first\nINJECTED=second"}

	t.Run("env", func(t *testing.T) {
		provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}

		stdout, _, err := runCommand(newFakeFetchCmd(provider), "fetch", "--config", configJSON)

		require.ErrorContains(t, err, "cannot print B_MULTI in env format")
		assert.NotContains(t, err.Error(), "INJECTED")
		assert.Empty(t, stdout)
	})

	t.Run("export still prints it", func(t *testing.T) {
		provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}

		stdout, _, err := runCommand(newFakeFetchCmd(provider), "fetch", "--config", configJSON, "--format=export")

		require.NoError(t, err)
		assert.Equal(t, "export A_PLAIN='one'\nexport B_MULTI='first\nINJECTED=second'\n", stdout)
	})
}

func TestCheckEnvValues(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]string
		wantErr string
	}{
		{name: "no values", values: nil},
		{name: "ordinary values", values: map[string]string{"A": "plain", "B": "multi\nline", "C": ""}},
		{name: "NUL byte", values: map[string]string{"A": "ab\x00cd"}, wantErr: "cannot use A as an environment value"},
		{
			name:    "names every offender in order",
			values:  map[string]string{"Z": "\x00", "OK": "fine", "B": "x\x00"},
			wantErr: "cannot use B, Z as an environment value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkEnvValues(tt.values)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// The kernel rejects an environment holding a NUL with a bare "invalid
// argument". exec must refuse first and say which variable is at fault.
func TestExecCmd_RejectsValueWithNUL(t *testing.T) {
	const configJSON = `{"secrets":{"NUL_VALUE":{"source":"fake","ref":"/remote/nul"},"FINE":{"source":"fake","ref":"/remote/fine"}}}`
	remote := map[string]string{"/remote/nul": "secret-head\x00secret-tail", "/remote/fine": "fine"}

	result, err := runFakeExec(t, configJSON, remote)

	require.ErrorContains(t, err, "cannot use NUL_VALUE as an environment value")
	assert.NotContains(t, err.Error(), "secret-head")
	assert.NotContains(t, err.Error(), "secret-tail")
	assert.Zero(t, result.executed)
}

// fetch prints nothing for a value no environment can hold, in any format.
func TestFetchCmd_RejectsValueWithNUL(t *testing.T) {
	const configJSON = `{"secrets":{"NUL_VALUE":{"source":"fake","ref":"/remote/nul"}}}`
	remote := map[string]string{"/remote/nul": "secret-head\x00secret-tail"}

	for _, format := range []string{"env", "export", "json"} {
		provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}

		stdout, _, err := runCommand(newFakeFetchCmd(provider), "fetch", "--config", configJSON, "--format="+format)

		require.ErrorContains(t, err, "cannot use NUL_VALUE as an environment value", format)
		assert.NotContains(t, err.Error(), "secret-head", format)
		assert.Empty(t, stdout, format)
	}
}

func TestExecCmd_CommandLookupFailures(t *testing.T) {
	dir := t.TempDir()
	notExecutable := filepath.Join(dir, "not-executable")
	require.NoError(t, os.WriteFile(notExecutable, []byte("#!/bin/sh\n"), 0o600))

	// A PATH search skips files that are not executable.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	tests := []struct {
		name    string
		command string
		wantErr string
	}{
		{name: "name not on PATH", command: "secret-injector-no-such-command", wantErr: "command not found: secret-injector-no-such-command"},
		{name: "name on PATH without execute permission", command: "not-executable", wantErr: "command not found: not-executable"},
		{name: "path that does not exist", command: filepath.Join(dir, "absent"), wantErr: "command not found: "},
		{name: "file without execute permission", command: notExecutable, wantErr: "cannot execute " + notExecutable + ": permission denied"},
		{name: "directory", command: dir, wantErr: "cannot execute " + dir + ": "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, err := runExec(t, []string{"app", "exec", "--config", `{"secrets":{}}`, "--", tt.command})

			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, started)
		})
	}
}

// A failed execve is reported with the binary it was for, not as a bare errno.
func TestExecCmd_ReportsWhichBinaryFailedToStart(t *testing.T) {
	child, err := os.Executable()
	require.NoError(t, err)
	execCommand := newExecCmd(
		func(*cli.Command) *loader.Registry { return loader.New(nil) },
		func(string, []string, []string) error { return syscall.ENOEXEC },
	)

	_, _, err = runCommand(execCommand, "exec", "--config", `{"secrets":{}}`, "--", child)

	require.ErrorIs(t, err, syscall.ENOEXEC)
	assert.ErrorContains(t, err, "execute "+child+": ")
}
