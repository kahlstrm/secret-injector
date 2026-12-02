package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "simple", input: "simple", want: "'simple'"},
		{name: "with space", input: "with space", want: "'with space'"},
		{name: "single quote", input: "it's quoted", want: `'it'\''s quoted'`},
		{name: "multiple quotes", input: "a'b'c", want: `'a'\''b'\''c'`},
		{name: "dollar sign", input: "$HOME", want: "'$HOME'"},
		{name: "backticks", input: "`cmd`", want: "'`cmd`'"},
		{name: "empty", input: "", want: "''"},
		{name: "newline", input: "line1\nline2", want: "'line1\nline2'"},
		{name: "special chars", input: "a&b|c;d", want: "'a&b|c;d'"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shellQuote(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMergeEnv(t *testing.T) {
	tests := []struct {
		name     string
		current  []string
		secrets  map[string]string
		wantKeys map[string]string
	}{
		{
			name:     "empty both",
			current:  nil,
			secrets:  nil,
			wantKeys: map[string]string{},
		},
		{
			name:     "only current env",
			current:  []string{"FOO=bar", "BAZ=qux"},
			secrets:  nil,
			wantKeys: map[string]string{"FOO": "bar", "BAZ": "qux"},
		},
		{
			name:     "only secrets",
			current:  nil,
			secrets:  map[string]string{"SECRET": "value"},
			wantKeys: map[string]string{"SECRET": "value"},
		},
		{
			name:     "secrets override existing",
			current:  []string{"FOO=old", "BAR=keep"},
			secrets:  map[string]string{"FOO": "new"},
			wantKeys: map[string]string{"FOO": "new", "BAR": "keep"},
		},
		{
			name:     "add new secrets to existing",
			current:  []string{"EXISTING=val"},
			secrets:  map[string]string{"NEW": "secret"},
			wantKeys: map[string]string{"EXISTING": "val", "NEW": "secret"},
		},
		{
			name:     "handles values with equals signs",
			current:  []string{"URL=http://host?a=1&b=2"},
			secrets:  map[string]string{"CONN": "user=admin"},
			wantKeys: map[string]string{"URL": "http://host?a=1&b=2", "CONN": "user=admin"},
		},
		{
			name:     "handles empty values",
			current:  []string{"EMPTY="},
			secrets:  map[string]string{"ALSO_EMPTY": ""},
			wantKeys: map[string]string{"EMPTY": "", "ALSO_EMPTY": ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mergeEnv(tt.current, tt.secrets)

			// Parse result back into map for easier assertion
			got := make(map[string]string)
			for _, e := range result {
				k, v, ok := strings.Cut(e, "=")
				require.True(t, ok, "entry %q has no '='", e)
				got[k] = v
			}

			assert.Equal(t, tt.wantKeys, got)
		})
	}
}

func TestParseVars(t *testing.T) {
	tests := []struct {
		name        string
		in          []string
		want        map[string]string
		errContains string
	}{
		{name: "empty", in: nil, want: map[string]string{}},
		{name: "single", in: []string{"STAGE=prod"}, want: map[string]string{"STAGE": "prod"}},
		{name: "multiple", in: []string{"STAGE=prod", "AWS_REGION=eu-west-1"}, want: map[string]string{"STAGE": "prod", "AWS_REGION": "eu-west-1"}},
		{name: "value contains equals", in: []string{"TOKEN=a=b=c"}, want: map[string]string{"TOKEN": "a=b=c"}},
		{name: "empty value", in: []string{"STAGE="}, want: map[string]string{"STAGE": ""}},
		{name: "missing equals", in: []string{"STAGE"}, errContains: "expected NAME=VALUE"},
		{name: "empty name", in: []string{"=prod"}, errContains: "expected NAME=VALUE"},
		{name: "duplicate name", in: []string{"STAGE=prod", "STAGE=dev"}, errContains: "duplicate --var name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseVars(tt.in)
			if tt.errContains != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAWSOptions(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		args    []string
		wantAWS loader.AWSOptions
	}{
		{name: "empty", wantAWS: loader.AWSOptions{}},
		{
			name: "environment variables",
			env: map[string]string{
				"SECRET_INJECTOR_AWS_PROFILE": "development",
				"SECRET_INJECTOR_AWS_REGION":  "eu-west-1",
			},
			wantAWS: loader.AWSOptions{Profile: "development", Region: "eu-west-1"},
		},
		{
			name: "flags override environment variables",
			env: map[string]string{
				"SECRET_INJECTOR_AWS_PROFILE": "development",
				"SECRET_INJECTOR_AWS_REGION":  "eu-west-1",
			},
			args:    []string{"--aws-profile", "production", "--aws-region", "us-east-2"},
			wantAWS: loader.AWSOptions{Profile: "production", Region: "us-east-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SECRET_INJECTOR_AWS_PROFILE", "")
			t.Setenv("SECRET_INJECTOR_AWS_REGION", "")
			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			var got loader.AWSOptions
			cmd := &cli.Command{
				Flags: awsFlags(),
				Action: func(_ context.Context, command *cli.Command) error {
					got = awsOptions(command)
					return nil
				},
			}
			err := cmd.Run(context.Background(), append([]string{"app"}, tt.args...))
			require.NoError(t, err)
			assert.Equal(t, tt.wantAWS, got)
		})
	}
}

func TestValidateCmd_WithVarSubstitution(t *testing.T) {
	stdout, stderr, err := runCommand(validateCmd(),
		"validate",
		"--config", `{"secrets":{"X":{"source":"aws_ssm","ref":"/app/{{.STAGE}}/db"}}}`,
		"--var", "STAGE=prod",
		"--debug",
	)

	require.NoError(t, err)
	assert.Contains(t, stdout, `"source": "aws_ssm"`)
	assert.Contains(t, stdout, `"ref": "/app/prod/db"`)
	assert.Empty(t, stderr)
}

func TestValidateCmd_PrintsParsedConfig(t *testing.T) {
	const configJSON = `{"secrets":{"API_KEY":{"source":"aws_ssm","ref":"/app/api-key","optional":true}}}`

	// --debug is the flag's original name and must keep working.
	for _, flag := range []string{"--print", "--debug"} {
		t.Run(flag, func(t *testing.T) {
			stdout, stderr, err := runCommand(validateCmd(), "validate", "--config", configJSON, flag)

			require.NoError(t, err)
			assert.JSONEq(t, configJSON, stdout)
			assert.Empty(t, stderr)
		})
	}
}

func TestValidateCmd_AllowsUnusedVar(t *testing.T) {
	stdout, stderr, err := runCommand(validateCmd(),
		"validate",
		"--config", `{"secrets":{"X":{"source":"aws_ssm","ref":"/app/{{.STAGE}}/db"}}}`,
		"--var", "STAGE=prod",
		"--var", "EXTRA=value",
	)

	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
}

func TestValidateCmd_MissingVarFails(t *testing.T) {
	cmd := &cli.Command{Commands: []*cli.Command{validateCmd()}}

	err := cmd.Run(context.Background(), []string{
		"app",
		"validate",
		"--config", `{"secrets":{"X":{"source":"aws_ssm","ref":"/app/{{.STAGE}}/db"}}}`,
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), `map has no entry for key "STAGE"`)
}

func TestValidateCmd_UnknownSourceFails(t *testing.T) {
	cmd := &cli.Command{Commands: []*cli.Command{validateCmd()}}

	err := cmd.Run(context.Background(), []string{
		"app",
		"validate",
		"--config", `{"secrets":{"X":{"source":"custom","ref":"/app/db"}}}`,
	})

	require.ErrorIs(t, err, loader.ErrUnknownSource)
	assert.Contains(t, err.Error(), "supported sources are")
}

func TestFetchCmd_AllowsUnusedVar(t *testing.T) {
	stdout, stderr, err := runCommand(fetchCmd(),
		"fetch",
		"--config", `{"secrets":{}}`,
		"--var", "EXTRA=value",
	)

	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
}

func TestValidateCmd_ConfigFileOverridesDefault(t *testing.T) {
	configDir := t.TempDir()
	t.Chdir(configDir)
	err := os.WriteFile("secret-injector.yaml", []byte("invalid: true\n"), 0o600)
	require.NoError(t, err)

	configPath := filepath.Join(configDir, "config.yaml")
	err = os.WriteFile(configPath, []byte("secrets:\n  X:\n    source: aws_ssm\n    ref: /app/{{.STAGE}}/db\n"), 0o600)
	require.NoError(t, err)

	stdout, stderr, runErr := runCommand(validateCmd(),
		"validate",
		"--config-file", configPath,
		"--var", "STAGE=prod",
		"--debug",
	)

	require.NoError(t, runErr)
	assert.Contains(t, stdout, `"ref": "/app/prod/db"`)
	assert.Empty(t, stderr)
}

func TestValidateCmd_ConfigFileStdin(t *testing.T) {
	var stdout, stderr bytes.Buffer
	root := &cli.Command{
		Commands:  []*cli.Command{validateCmd()},
		Reader:    strings.NewReader("secrets:\n  X:\n    source: aws_ssm\n    ref: /app/{{.STAGE}}/db\n"),
		Writer:    &stdout,
		ErrWriter: &stderr,
	}

	err := root.Run(context.Background(), []string{
		"app",
		"validate",
		"--config-file", "-",
		"--var", "STAGE=prod",
		"--debug",
	})

	require.NoError(t, err)
	assert.Contains(t, stdout.String(), `"ref": "/app/prod/db"`)
	assert.Empty(t, stderr.String())
}

func TestValidateCmd_DefaultConfigFile(t *testing.T) {
	t.Chdir(t.TempDir())
	err := os.WriteFile("secret-injector.yaml", []byte("secrets:\n  X:\n    source: aws_ssm\n    ref: /app/{{.STAGE}}/db\n"), 0o600)
	require.NoError(t, err)

	stdout, stderr, runErr := runCommand(validateCmd(),
		"validate",
		"--var", "STAGE=prod",
		"--debug",
	)

	require.NoError(t, runErr)
	assert.Contains(t, stdout, `"ref": "/app/prod/db"`)
	assert.Empty(t, stderr)
}

func TestValidateCmd_MissingDefaultConfigFile(t *testing.T) {
	t.Chdir(t.TempDir())
	cmd := &cli.Command{Commands: []*cli.Command{validateCmd()}}

	err := cmd.Run(context.Background(), []string{"app", "validate"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret-injector.yaml")
}

func TestValidateCmd_InlineConfigOverridesDefault(t *testing.T) {
	t.Chdir(t.TempDir())
	err := os.WriteFile("secret-injector.yaml", []byte("invalid: true\n"), 0o600)
	require.NoError(t, err)

	cmd := &cli.Command{Commands: []*cli.Command{validateCmd()}}
	err = cmd.Run(context.Background(), []string{
		"app",
		"validate",
		"--config", `{"secrets":{}}`,
	})

	require.NoError(t, err)
}

func TestValidateCmd_RejectsConfigAndConfigFileTogether(t *testing.T) {
	cmd := &cli.Command{Commands: []*cli.Command{validateCmd()}}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	err := os.WriteFile(configPath, []byte("secrets:\n  X:\n    source: aws_ssm\n    ref: /app/db\n"), 0o600)
	require.NoError(t, err)

	err = cmd.Run(context.Background(), []string{
		"app",
		"validate",
		"--config-file", configPath,
		"--config", `{"secrets":{}}`,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only one of --config or --config-file")
}

func TestExecCmd_NoCommand(t *testing.T) {
	cmd := &cli.Command{
		Commands: []*cli.Command{execCmd()},
	}

	// exec with config but no command should error
	err := cmd.Run(context.Background(), []string{"app", "exec", "--config", `{"secrets":{}}`})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no command specified")
}

func TestExecCmd_CommandNotFound(t *testing.T) {
	cmd := &cli.Command{
		Commands: []*cli.Command{execCmd()},
	}

	// exec with non-existent command should error
	err := cmd.Run(context.Background(), []string{"app", "exec", "--config", `{"secrets":{}}`, "--", "this-command-does-not-exist-12345"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// fakeResolver answers from values and records the refs it is asked for.
type fakeResolver struct {
	values map[string]string
	calls  [][]string
}

func (f *fakeResolver) Resolve(_ context.Context, refs []string) (map[string]string, error) {
	f.calls = append(f.calls, append([]string(nil), refs...))
	out := make(map[string]string, len(refs))
	for _, ref := range refs {
		if value, ok := f.values[ref]; ok {
			out[ref] = value
		}
	}
	return out, nil
}

type fakeProvider struct {
	source   string
	resolver *fakeResolver
	builds   int
}

func (p *fakeProvider) Source() string { return p.source }

func (p *fakeProvider) Build(context.Context, loader.WarningHandler) (loader.Resolver, error) {
	p.builds++
	return p.resolver, nil
}

func TestExecCmd_KeepExisting(t *testing.T) {
	const configJSON = `{"secrets":{` +
		`"KEEP_EXISTING_A":{"source":"fake","ref":"/remote/a"},` +
		`"KEEP_EXISTING_B":{"source":"fake","ref":"/remote/b"}}}`
	remote := map[string]string{"/remote/a": "remote-a", "/remote/b": "remote-b"}

	// Any executable path satisfies the command lookup; the exec itself is faked.
	child, err := os.Executable()
	require.NoError(t, err)

	tests := []struct {
		name string
		// env holds the variables set before the command runs; the rest are unset.
		env      map[string]string
		flags    []string
		wantEnv  map[string]string
		wantRefs []string
	}{
		{
			name:     "default overwrites a non-empty variable",
			env:      map[string]string{"KEEP_EXISTING_A": "local-a"},
			wantEnv:  map[string]string{"KEEP_EXISTING_A": "remote-a", "KEEP_EXISTING_B": "remote-b"},
			wantRefs: []string{"/remote/a", "/remote/b"},
		},
		{
			name:     "keep-existing keeps a non-empty variable and skips its lookup",
			env:      map[string]string{"KEEP_EXISTING_A": "local-a"},
			flags:    []string{"--keep-existing"},
			wantEnv:  map[string]string{"KEEP_EXISTING_A": "local-a", "KEEP_EXISTING_B": "remote-b"},
			wantRefs: []string{"/remote/b"},
		},
		{
			name:     "keep-existing resolves unset variables",
			flags:    []string{"--keep-existing"},
			wantEnv:  map[string]string{"KEEP_EXISTING_A": "remote-a", "KEEP_EXISTING_B": "remote-b"},
			wantRefs: []string{"/remote/a", "/remote/b"},
		},
		{
			name:     "keep-existing resolves an empty variable",
			env:      map[string]string{"KEEP_EXISTING_A": "", "KEEP_EXISTING_B": "local-b"},
			flags:    []string{"--keep-existing"},
			wantEnv:  map[string]string{"KEEP_EXISTING_A": "remote-a", "KEEP_EXISTING_B": "local-b"},
			wantRefs: []string{"/remote/a"},
		},
		{
			name:    "keep-existing skips resolution when every variable is set",
			env:     map[string]string{"KEEP_EXISTING_A": "local-a", "KEEP_EXISTING_B": "local-b"},
			flags:   []string{"--keep-existing"},
			wantEnv: map[string]string{"KEEP_EXISTING_A": "local-a", "KEEP_EXISTING_B": "local-b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name := range tt.wantEnv {
				t.Setenv(name, "")
				require.NoError(t, os.Unsetenv(name))
			}
			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}
			var gotBinary string
			var gotArgs, gotEnv []string
			cmd := &cli.Command{Commands: []*cli.Command{newExecCmd(
				func(*cli.Command) *loader.Registry { return loader.New(nil, provider) },
				func(binary string, args []string, env []string) error {
					gotBinary, gotArgs, gotEnv = binary, args, env
					return nil
				},
			)}}

			args := append([]string{"app", "exec", "--config", configJSON}, tt.flags...)
			err := cmd.Run(context.Background(), append(args, "--", child, "child-arg"))
			require.NoError(t, err)

			assert.Equal(t, child, gotBinary)
			assert.Equal(t, []string{child, "child-arg"}, gotArgs)

			env := make(map[string]string, len(gotEnv))
			for _, e := range gotEnv {
				name, value, _ := strings.Cut(e, "=")
				env[name] = value
			}
			for name, want := range tt.wantEnv {
				assert.Equal(t, want, env[name], name)
			}

			if tt.wantRefs == nil {
				assert.Zero(t, provider.builds, "no resolver should be built when nothing is resolved")
				assert.Empty(t, provider.resolver.calls)
				return
			}
			require.Len(t, provider.resolver.calls, 1)
			assert.ElementsMatch(t, tt.wantRefs, provider.resolver.calls[0])
		})
	}
}

// These run the built binary: exec replaces the process on success, and the
// exit status is what a calling shell sees. Secrets are empty, so no backend is
// contacted.
func TestBuiltBinary(t *testing.T) {
	binary := buildBinary(t, "")
	const emptyConfig = `{"secrets":{}}`

	tests := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{
			name: "exec runs the command",
			args: []string{"exec", "--config", emptyConfig, "--", "echo", "hello"},
			want: "hello\n",
		},
		{
			name: "exec passes the environment through",
			env:  []string{"TEST_INHERIT_VAR=inherited_value"},
			args: []string{"exec", "--config", emptyConfig, "--", "/bin/sh", "-c", `printf '%s\n' "$TEST_INHERIT_VAR"`},
			want: "inherited_value\n",
		},
		{
			name: "fetch --format=export prints nothing for an empty config",
			args: []string{"fetch", "--config", emptyConfig, "--format=export"},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runCmd := exec.Command(binary, tt.args...)
			runCmd.Env = tt.env
			var stdout, stderr bytes.Buffer
			runCmd.Stdout = &stdout
			runCmd.Stderr = &stderr

			err := runCmd.Run()

			require.NoError(t, err, "stderr=%s", stderr.String())
			assert.Equal(t, tt.want, stdout.String())
		})
	}
}

// runCommand runs one subcommand in-process under a root command and returns
// what it wrote to the root's writers.
func runCommand(sub *cli.Command, args ...string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	root := &cli.Command{Commands: []*cli.Command{sub}, Writer: &out, ErrWriter: &errOut}
	err = root.Run(context.Background(), append([]string{"app"}, args...))
	return out.String(), errOut.String(), err
}

// newFakeFetchCmd builds `fetch` over provider alone, reporting warnings the
// way the real command does.
func newFakeFetchCmd(provider *fakeProvider) *cli.Command {
	return newFetchCmd(func(c *cli.Command) *loader.Registry {
		return loader.New(warnTo(c.Root().ErrWriter), provider)
	})
}

func TestFetchCmd_Formats(t *testing.T) {
	// B before A, so sorted output differs from config order.
	const configJSON = `{"secrets":{` +
		`"B_SECOND":{"source":"fake","ref":"/remote/second"},` +
		`"A_FIRST":{"source":"fake","ref":"/remote/first"}}}`
	plain := map[string]string{"/remote/first": "one", "/remote/second": "two"}
	quoted := map[string]string{"/remote/first": "one", "/remote/second": `it's "quoted" $HOME`}

	tests := []struct {
		name   string
		remote map[string]string
		args   []string
		want   string
	}{
		{
			name:   "env is the default",
			remote: plain,
			want:   "A_FIRST=one\nB_SECOND=two\n",
		},
		{
			name:   "env",
			remote: plain,
			args:   []string{"--format=env"},
			want:   "A_FIRST=one\nB_SECOND=two\n",
		},
		{
			name:   "export quotes values for a POSIX shell",
			remote: quoted,
			args:   []string{"--format=export"},
			want:   "export A_FIRST='one'\nexport B_SECOND='it'\\''s \"quoted\" $HOME'\n",
		},
		{
			name:   "json is an indented object",
			remote: quoted,
			args:   []string{"--format=json"},
			want:   "{\n  \"A_FIRST\": \"one\",\n  \"B_SECOND\": \"it's \\\"quoted\\\" $HOME\"\n}\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: tt.remote}}
			args := append([]string{"fetch", "--config", configJSON}, tt.args...)

			stdout, stderr, err := runCommand(newFakeFetchCmd(provider), args...)

			require.NoError(t, err)
			assert.Equal(t, tt.want, stdout)
			assert.Empty(t, stderr)
		})
	}
}

// The real command and registry, with nothing to resolve: no backend is
// contacted, and only json prints anything.
func TestFetchCmd_EmptyConfig(t *testing.T) {
	tests := []struct {
		args []string
		want string
	}{
		{args: nil, want: ""},
		{args: []string{"--format=env"}, want: ""},
		{args: []string{"--format=export"}, want: ""},
		{args: []string{"--format=json"}, want: "{}\n"},
	}

	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			args := append([]string{"fetch", "--config", `{"secrets":{}}`}, tt.args...)

			stdout, stderr, err := runCommand(fetchCmd(), args...)

			require.NoError(t, err)
			assert.Equal(t, tt.want, stdout)
			assert.Empty(t, stderr)
		})
	}
}

func TestFetchCmd_OptionalMissingSecretWarns(t *testing.T) {
	const configJSON = `{"secrets":{` +
		`"PRESENT":{"source":"fake","ref":"/remote/present"},` +
		`"ABSENT":{"source":"fake","ref":"/remote/absent","optional":true}}}`
	provider := &fakeProvider{source: "fake", resolver: &fakeResolver{
		values: map[string]string{"/remote/present": "value"},
	}}

	stdout, stderr, err := runCommand(newFakeFetchCmd(provider), "fetch", "--config", configJSON)

	require.NoError(t, err)
	assert.Equal(t, "PRESENT=value\n", stdout)
	assert.Equal(t, "warning: optional secret not found for env \"ABSENT\" (source \"fake\", ref \"/remote/absent\")\n", stderr)
}

// failingWriter rejects every write, like a full device, and counts the attempts.
type failingWriter struct {
	err    error
	writes int
}

func (w *failingWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, w.err
}

// Output that cannot be written must fail the command in every format, at the
// first failed write, not leave a caller with a zero exit status and partial or
// no values.
func TestFetchCmd_WriteErrorFails(t *testing.T) {
	errWrite := errors.New("no space left on device")
	// Two values, so a writer that carried on after the first failure would
	// show as a second attempt.
	const configJSON = `{"secrets":{` +
		`"X":{"source":"fake","ref":"/remote/x"},` +
		`"Y":{"source":"fake","ref":"/remote/y"}}}`

	for _, format := range []string{"env", "export", "json"} {
		t.Run(format, func(t *testing.T) {
			provider := &fakeProvider{source: "fake", resolver: &fakeResolver{
				values: map[string]string{"/remote/x": "one", "/remote/y": "two"},
			}}
			out := &failingWriter{err: errWrite}
			root := &cli.Command{
				Commands:  []*cli.Command{newFakeFetchCmd(provider)},
				Writer:    out,
				ErrWriter: io.Discard,
			}

			err := root.Run(context.Background(), []string{
				"app", "fetch", "--config", configJSON, "--format=" + format,
			})

			require.ErrorIs(t, err, errWrite)
			assert.Equal(t, 1, out.writes, "output should stop at the first failed write")
		})
	}
}

func TestFetchCmd_UnknownFormatSkipsResolution(t *testing.T) {
	provider := &fakeProvider{source: "fake", resolver: &fakeResolver{}}

	stdout, _, err := runCommand(newFakeFetchCmd(provider),
		"fetch", "--config", `{"secrets":{"X":{"source":"fake","ref":"/remote/x"}}}`, "--format=yaml")

	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown format "yaml"`)
	assert.Empty(t, stdout)
	assert.Zero(t, provider.builds, "no backend should be contacted for an unknown format")
}

// The files under examples/ are documentation; each has to validate in a
// variant that links its backends.
func TestExamples_Validate(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "examples", "*"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			if strings.HasPrefix(filepath.Base(path), "gcp-") && !slices.Contains(variantSources, "gcp_secretmanager") {
				t.Skip("needs the gcp variant")
			}

			_, stderr, err := runCommand(validateCmd(), "validate", "--config-file", path, "--var", "STAGE=prod")

			require.NoError(t, err)
			assert.Empty(t, stderr)
		})
	}
}

// Every source the registry provides has to pass validation.
func TestValidateCmd_AcceptsEveryRegisteredSource(t *testing.T) {
	registry := loader.Default(nil)

	for _, source := range variantSources {
		t.Run(source, func(t *testing.T) {
			_, stderr, err := runCommand(validateCmd(),
				"validate",
				"--config", `{"secrets":{"X":{"source":"`+source+`","ref":"some-ref"}}}`,
			)

			require.NoError(t, err, "config validation rejected a registered source")
			assert.Empty(t, stderr)
			require.NoError(t, registry.ValidateSource(source),
				"registry does not provide a source the config validator accepts")
		})
	}
}
