package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

// runExec runs args under the real root command, with a registry that has no
// backends and a fake in place of the call that replaces the process. It returns
// the argument vector of every command that would have been started.
func runExec(t *testing.T, args []string) ([][]string, error) {
	t.Helper()

	var started [][]string
	root := newRootCmd(newExecCmd(
		func(*cli.Command) *loader.Registry { return loader.New(nil) },
		func(_ string, args []string, _ []string) error {
			started = append(started, args)
			return nil
		},
	))
	root.Writer, root.ErrWriter = io.Discard, io.Discard
	err := root.Run(context.Background(), args)
	return started, err
}

// The child's arguments must reach it verbatim and must not reconfigure exec,
// whether or not the caller wrote the delimiter.
func TestRun_ExecPassesChildArgumentsThrough(t *testing.T) {
	const configJSON = `{"secrets":{}}`
	// Any executable path satisfies the command lookup; the exec itself is faked.
	child, err := os.Executable()
	require.NoError(t, err)

	tests := []struct {
		name     string
		args     []string
		wantArgs []string
	}{
		{
			name:     "with delimiter",
			args:     []string{"app", "exec", "--config", configJSON, "--", child, "--config", "BROKEN", "-f", "other.yaml", "--var", "A=B"},
			wantArgs: []string{child, "--config", "BROKEN", "-f", "other.yaml", "--var", "A=B"},
		},
		{
			name:     "without delimiter",
			args:     []string{"app", "exec", "--config", configJSON, child, "--config", "BROKEN", "-f", "other.yaml", "--var", "A=B"},
			wantArgs: []string{child, "--config", "BROKEN", "-f", "other.yaml", "--var", "A=B"},
		},
		{
			name:     "child flag the injector does not define",
			args:     []string{"app", "exec", "--config", configJSON, child, "--unknown-to-injector", "-x"},
			wantArgs: []string{child, "--unknown-to-injector", "-x"},
		},
		{
			name:     "child flags the injector answers itself",
			args:     []string{"app", "exec", "--config", configJSON, child, "--help", "-h", "--version"},
			wantArgs: []string{child, "--help", "-h", "--version"},
		},
		{
			name:     "inline flag value",
			args:     []string{"app", "exec", "--config=" + configJSON, child, "--config", "BROKEN"},
			wantArgs: []string{child, "--config", "BROKEN"},
		},
		{
			name:     "boolean flag before the command",
			args:     []string{"app", "exec", "--keep-existing", "--config", configJSON, child, "--var", "A=B"},
			wantArgs: []string{child, "--var", "A=B"},
		},
		{
			name:     "delimiter before the subcommand",
			args:     []string{"app", "--", "exec", "--config", configJSON, child, "--config", "BROKEN"},
			wantArgs: []string{child, "--config", "BROKEN"},
		},
		{
			name:     "flag written with surrounding whitespace",
			args:     []string{"app", "exec", " --config ", configJSON, child, "--config", "BROKEN"},
			wantArgs: []string{child, "--config", "BROKEN"},
		},
		{
			name:     "child arguments that look like delimiters",
			args:     []string{"app", "exec", "--config", configJSON, child, "-", "--", "-1", "", " -- "},
			wantArgs: []string{child, "-", "--", "-1", "", " -- "},
		},
		{
			name:     "delimiter given twice",
			args:     []string{"app", "exec", "--config", configJSON, "--", child, "--", "--config", "BROKEN"},
			wantArgs: []string{child, "--", "--config", "BROKEN"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, err := runExec(t, tt.args)

			require.NoError(t, err)
			require.Len(t, started, 1)
			assert.Equal(t, tt.wantArgs, started[0])
		})
	}
}

// A flag value made of whitespace is a value. It must not take the next
// argument in its place and leave the command's arguments to be read as flags.
func TestRun_ExecBlankInlineValueDoesNotShiftTheCommand(t *testing.T) {
	child, err := os.Executable()
	require.NoError(t, err)

	started, err := runExec(t, []string{"app", "exec", "--config", `{"secrets":{}}`, "--var= ", child, "--config", "BROKEN"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--var")
	assert.Empty(t, started)
}

// The completion scripts append the completion flag to the line typed so far and
// evaluate it. That must never start the command, wherever the flag ends up.
func TestRun_ExecDoesNotRunChildForCompletionRequest(t *testing.T) {
	const configJSON = `{"secrets":{}}`
	child, err := os.Executable()
	require.NoError(t, err)

	for _, args := range [][]string{
		{"app", "exec", "--config", configJSON, child, "a", "--generate-shell-completion"},
		{"app", "exec", "--config", configJSON, "--", child, "a", "--generate-shell-completion"},
		{"app", "exec", "--config", configJSON, "--", child, "--", "--generate-shell-completion"},
		{"app", "--", "exec", "--config", configJSON, child, "a", "--generate-shell-completion"},
		{"app", "exec", child, "--generate-shell-completion"},
		{"app", "exec", "--config", configJSON, "--generate-shell-completion"},
	} {
		started, err := runExec(t, args)

		require.NoError(t, err, "%v", args)
		assert.Empty(t, started, "%v", args)
	}
}

// The CLI library stops reading flags at the command name, except when the
// argument after it is "--" or blank: it then drops the "--", or keeps reading
// the command's arguments as exec's own flags. Neither may happen silently.
func TestRun_ExecRefusesArgumentsItCannotPassVerbatim(t *testing.T) {
	const configJSON = `{"secrets":{}}`
	child, err := os.Executable()
	require.NoError(t, err)

	for _, args := range [][]string{
		{"app", "exec", "--config", configJSON, child, "--", "x"},
		{"app", "exec", "--config", configJSON, child, " -- ", "x"},
		{"app", "exec", "--config", configJSON, child, "", "--config", "BROKEN"},
		{"app", "exec", "--config", configJSON, child, " ", "--config", "BROKEN"},
		{"app", "exec", "--config", configJSON, child, "", "--config", configJSON},
		{"app", "exec", "--config", configJSON, child, "", "--keep-existing", "x"},
		{"app", "exec", "--config", configJSON, child, "", "x", "--var", "A=B"},
		{"app", "exec", "--config", configJSON, child, "", "--", "x"},
		{"app", "exec", "--config", configJSON, child, "", "--var", "A=B", "--", "x"},
		{"app", "--", "exec", "--config", configJSON, child, "", "--keep-existing"},
	} {
		started, err := runExec(t, args)

		require.ErrorIs(t, err, errCommandArgsNotVerbatim, "%q", args)
		assert.Empty(t, started, "%q", args)
	}
}

// With the delimiter written, the same arguments reach the command unchanged.
func TestRun_ExecPassesDelimitedArgumentsVerbatim(t *testing.T) {
	const configJSON = `{"secrets":{}}`
	child, err := os.Executable()
	require.NoError(t, err)

	for _, childArgs := range [][]string{
		{"--", "x"},
		{" -- ", "x"},
		{"", "--config", "BROKEN"},
		{" ", "--keep-existing", "x"},
		{"", "--", "x"},
		{""},
		{"--generate-shell-completion", "x"},
	} {
		want := append([]string{child}, childArgs...)

		started, err := runExec(t, append([]string{"app", "exec", "--config", configJSON, "--"}, want...))

		require.NoError(t, err, "%q", childArgs)
		require.Len(t, started, 1, "%q", childArgs)
		assert.Equal(t, want, started[0])
	}

	t.Run("a blank argument alone needs no delimiter", func(t *testing.T) {
		started, err := runExec(t, []string{"app", "exec", "--config", configJSON, child, "", "x"})

		require.NoError(t, err)
		require.Len(t, started, 1)
		assert.Equal(t, []string{child, "", "x"}, started[0])
	})
}

// Exit status 0 means the command ran. The CLI library would answer a help
// flag itself with status 0: among the command's arguments after a blank one,
// and ahead of an argument it rejects, whose error it then drops along with
// the command.
func TestRun_ExecNeverSucceedsWithoutRunningTheCommand(t *testing.T) {
	const configJSON = `{"secrets":{}}`
	child, err := os.Executable()
	require.NoError(t, err)

	for _, args := range [][]string{
		// A help flag among the command's arguments.
		{"app", "exec", "--config", configJSON, child, "", "--help", "--not-known"},
		{"app", "exec", "--config", configJSON, child, " ", "-h", "--not-known"},
		{"app", "exec", "--config", configJSON, child, "", "--not-known", "--help"},
		{"app", "exec", "--config", configJSON, child, "", "--help"},
		{"app", "exec", "--config", configJSON, child, "", "x", "-h"},
		{"app", "--", "exec", "--config", configJSON, child, "", "--help", "--not-known"},
		// A help flag and a command.
		{"app", "exec", "--config", configJSON, "--help", child, "x"},
		{"app", "exec", "--help", "--", child},
		// A help flag ahead of something the library rejects.
		{"app", "exec", "--help", "--not-known", child},
		{"app", "exec", "--config", configJSON, "-h", "--not-known", child, "x"},
		{"app", "exec", "--config", configJSON, "--help", "--timeout", "not-a-duration", child},
		{"app", "exec", "--help", "--timeout=-1s", child},
		{"app", "exec", "--help", "--timeout=-1s"},
		{"app", "exec", "--help", "--keep-existing=bad"},
		{"app", "exec", "--help", "---help", child},
		{"app", "exec", "--help", "--config"},
		// Help and version of the root command.
		{"app", "--help", "exec", "--config", configJSON, child},
		{"app", "--version", "exec", "--config", configJSON, child},
		{"app", "--version", "exec"},
		{"app", "--help", "--not-known", "exec", "--", child, "ran"},
		{"app", "--version", "--not-known", "exec", "--", child, "ran"},
		{"app", "", "exec", "--", child, "ran"},
		{"app", "help", "exec", "--", child, "ran"},
		{"app", "help", "exec", child},
		{"app", "help", "no-such-command"},
		{"app", "no-such-command"},
		// Help and version together.
		{"app", "--help", "--version"},
		{"app", "--version", "help"},
		{"app", "--version", "help", "exec"},
		{"app", "help", "help", "exec"},
		// The completion commands follow the same rules.
		{"app", "--version", "completion"},
		{"app", "--version", "completion", "bash"},
		{"app", "completion", "no-such-shell"},
		{"app", "completion", "bash", "extra"},
		{"app", "completion", "bash", "--help", "extra"},
		{"app", "completion", "--help", "--not-known"},
		{"app", "completion", "--help", "bash", "extra"},
		{"app", "completion", "help", "no-such-shell"},
		{"app", "completion", "help", "bash", "extra"},
		{"app", "completion", "--help", "help", "bash"},
	} {
		started, err := runExec(t, args)

		require.Error(t, err, "%q", args)
		assert.Empty(t, started, "%q", args)
	}

	t.Run("help with nothing else is not an error", func(t *testing.T) {
		for _, args := range [][]string{
			{"app", "exec", "--help"},
			{"app", "exec", "--help", "--"},
			{"app", "exec", "--config", configJSON, "-h"},
			{"app", "exec", "--help", "--config", configJSON, "--keep-existing", "--var=A=B", " --unset ", "NAME", "-f", "x.yaml"},
			{"app", "help", "exec"},
			{"app", "--help", "exec"},
			{"app", "--help"},
			{"app", "-h"},
			{"app", "help"},
			{"app", "h"},
			{"app", "h", "exec"},
			{"app", "--help", "help"},
			{"app", "--help", "help", "exec"},
			{"app", "help", "help"},
			{"app", "help", "completion"},
			{"app", "completion"},
			{"app", "completion", "--help"},
			{"app", "completion", "bash", "--help"},
			{"app", "completion", "bash", "-h"},
			{"app", "completion", "bash", "help"},
			{"app", "completion", "--help", "bash"},
			{"app", "completion", "help", "bash"},
			{"app", "--help", "completion"},
			{"app", "--help", "completion", "bash"},
			{"app", "completion", "bash"},
			{"app", "--version"},
			{"app", "-v"},
			{"app"},
		} {
			started, err := runExec(t, args)

			require.NoError(t, err, "%q", args)
			assert.Empty(t, started, "%q", args)
		}
	})
}

// "help" and "h" name the CLI library's help command, which this CLI does not
// use: exec's first argument is always the command to run.
func TestRun_ExecRunsCommandNamedHelp(t *testing.T) {
	const configJSON = `{"secrets":{}}`
	dir := t.TempDir()
	for _, name := range []string{"help", "h"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o700))
	}
	t.Setenv("PATH", dir)

	tests := []struct {
		name     string
		args     []string
		wantArgs []string
	}{
		{
			name:     "with delimiter",
			args:     []string{"app", "exec", "--config", configJSON, "--", "help", "a", "--help"},
			wantArgs: []string{"help", "a", "--help"},
		},
		{
			name:     "without delimiter",
			args:     []string{"app", "exec", "--config", configJSON, "help", "a"},
			wantArgs: []string{"help", "a"},
		},
		{
			name:     "alone",
			args:     []string{"app", "exec", "--config", configJSON, "--", "help"},
			wantArgs: []string{"help"},
		},
		{
			name:     "short name",
			args:     []string{"app", "exec", "--config", configJSON, "--", "h"},
			wantArgs: []string{"h"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started, err := runExec(t, tt.args)

			require.NoError(t, err)
			require.Len(t, started, 1)
			assert.Equal(t, tt.wantArgs, started[0])
		})
	}
}

// fetch and validate take no arguments. Without the CLI library's help command
// they would ignore the word and do their work: `fetch help` printed secrets.
func TestRun_CommandsWithoutArgumentsRefuseThem(t *testing.T) {
	const configJSON = `{"secrets":{"VALUE":{"source":"fake","ref":"/remote/value"}}}`

	run := func(t *testing.T, args ...string) (stdout string, calls int, err error) {
		t.Helper()
		resolver := &fakeResolver{values: map[string]string{"/remote/value": "secret-value"}}
		provider := &fakeProvider{source: "fake", resolver: resolver}
		newRegistry := func(*cli.Command) *loader.Registry { return loader.New(nil, provider) }
		root := newRootCmd(newFetchCmd(newRegistry), validateCmd())
		var out bytes.Buffer
		root.Writer, root.ErrWriter = &out, io.Discard
		err = root.Run(context.Background(), append([]string{"app"}, args...))
		return out.String(), len(resolver.calls), err
	}

	t.Run("help word prints help", func(t *testing.T) {
		for _, args := range [][]string{
			{"fetch", "--config", configJSON, "help"},
			{"fetch", "h"},
			{"fetch", "--help", "help"},
			{"validate", "--config", "not a config", "help"},
			{"validate", "h"},
		} {
			stdout, calls, err := run(t, args...)

			require.NoError(t, err, "%q", args)
			assert.Contains(t, stdout, "USAGE:", "%q", args)
			assert.NotContains(t, stdout, "secret-value", "%q", args)
			assert.Zero(t, calls, "%q", args)
		}
	})

	t.Run("anything else is refused before any work", func(t *testing.T) {
		for _, args := range [][]string{
			{"fetch", "--config", configJSON, "extra"},
			{"fetch", "--config", configJSON, "help", "extra"},
			{"fetch", "--config", configJSON, "--", "help", "--help"},
			{"validate", "--config", "not a config", "extra"},
		} {
			stdout, calls, err := run(t, args...)

			require.ErrorContains(t, err, "argument", "%q", args)
			assert.Empty(t, stdout, "%q", args)
			assert.Zero(t, calls, "%q", args)
		}
	})

	t.Run("without arguments the command runs", func(t *testing.T) {
		stdout, calls, err := run(t, "fetch", "--config", configJSON, "--format", "json")

		require.NoError(t, err)
		assert.Contains(t, stdout, "secret-value")
		assert.Equal(t, 1, calls)
	})
}

// Help for a completion command must print the help, not the script, wherever
// the request stands on the command line.
func TestRun_CompletionHelpPrintsHelpNotTheScript(t *testing.T) {
	run := func(t *testing.T, args ...string) string {
		t.Helper()
		root := newRootCmd()
		var out bytes.Buffer
		root.Writer, root.ErrWriter = &out, io.Discard
		require.NoError(t, root.Run(context.Background(), append([]string{"app"}, args...)), "%q", args)
		return out.String()
	}
	script := run(t, "completion", "bash")
	require.NotEmpty(t, script)

	for _, args := range [][]string{
		{"completion", "bash", "--help"},
		{"completion", "bash", "help"},
		{"completion", "--help", "bash"},
		{"completion", "-h", "bash"},
		{"completion", "help", "bash"},
		{"completion", "h", "bash"},
		{"--help", "completion", "bash"},
	} {
		stdout := run(t, args...)

		assert.Contains(t, stdout, "completion bash - Output bash completion script", "%q", args)
		assert.NotContains(t, stdout, script, "%q", args)
	}
}
