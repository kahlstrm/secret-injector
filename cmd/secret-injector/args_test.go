package main

import (
	"context"
	"io"
	"os"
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
