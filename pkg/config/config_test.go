package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad(t *testing.T) {
	acceptAnySource := WithSourceValidator(func(string) error { return nil })

	tests := []struct {
		name  string
		input string
		opts  []LoadOption
		want  Secrets
	}{
		{
			name: "yaml document",
			input: `secrets:
  DATABASE_PASSWORD:
    source: aws_ssm
    ref: /app/prod/db/password
  API_KEY:
    source: aws_secretsmanager
    ref: app/prod/api-key
    optional: true
`,
			want: Secrets{
				"DATABASE_PASSWORD": {Source: "aws_ssm", Ref: "/app/prod/db/password"},
				"API_KEY":           {Source: "aws_secretsmanager", Ref: "app/prod/api-key", Optional: true},
			},
		},
		{
			name:  "json document",
			input: `{"secrets": {"REDIS_PASSWORD": {"source": "aws_ssm", "ref": "/cache:password", "optional": true}}}`,
			want: Secrets{
				"REDIS_PASSWORD": {Source: "aws_ssm", Ref: "/cache:password", Optional: true},
			},
		},
		{
			name: "refs expand from vars",
			input: `secrets:
  DATABASE_PASSWORD:
    source: aws_ssm
    ref: /app/{{.STAGE}}/db/password
  API_KEY:
    source: aws_ssm
    ref: /shared/{{.AWS_REGION}}/api/{{.STAGE}}
`,
			opts: []LoadOption{WithVars(map[string]string{"STAGE": "prod", "AWS_REGION": "eu-west-1"})},
			want: Secrets{
				"DATABASE_PASSWORD": {Source: "aws_ssm", Ref: "/app/prod/db/password"},
				"API_KEY":           {Source: "aws_ssm", Ref: "/shared/eu-west-1/api/prod"},
			},
		},
		{
			name:  "ref templates allow pipelines and conditionals",
			input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "/app/{{printf \"%s\" .STAGE}}/{{if eq .STAGE \"prod\"}}stable{{else}}preview{{end}}"}}}`,
			opts:  []LoadOption{WithVars(map[string]string{"STAGE": "prod"})},
			want:  Secrets{"X": {Source: "aws_ssm", Ref: "/app/prod/stable"}},
		},
		{
			name:  "unused vars are ignored",
			input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "/app/{{.STAGE}}/db"}}}`,
			opts:  []LoadOption{WithVars(map[string]string{"STAGE": "prod", "EXTRA": "value"})},
			want:  Secrets{"X": {Source: "aws_ssm", Ref: "/app/prod/db"}},
		},
		{
			name:  "source validator accepts a custom source",
			input: `{"secrets": {"API_TOKEN": {"source": "custom_provider", "ref": "my/service/token"}}}`,
			opts:  []LoadOption{acceptAnySource},
			want:  Secrets{"API_TOKEN": {Source: "custom_provider", Ref: "my/service/token"}},
		},
		{
			name:  "any well-formed source loads without a source validator",
			input: `{"secrets": {"API_TOKEN": {"source": "custom_provider", "ref": "my/service/token"}}}`,
			want:  Secrets{"API_TOKEN": {Source: "custom_provider", Ref: "my/service/token"}},
		},
		{
			name:  "nil source validator is the same as none",
			input: `{"secrets": {"API_TOKEN": {"source": "custom_provider", "ref": "my/service/token"}}}`,
			opts:  []LoadOption{WithSourceValidator(nil)},
			want:  Secrets{"API_TOKEN": {Source: "custom_provider", Ref: "my/service/token"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(strings.NewReader(tt.input), tt.opts...)

			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.Secrets)
		})
	}
}

func TestLoad_Errors(t *testing.T) {
	stageProd := WithVars(map[string]string{"STAGE": "prod"})
	rejectSource := WithSourceValidator(func(string) error { return errors.New("source rejected") })

	tests := []struct {
		name        string
		input       string
		opts        []LoadOption
		errContains string
	}{
		{name: "missing secrets", input: `{}`, errContains: "missing required field 'secrets'"},
		{name: "unknown field", input: "secrets: {}\nextra: 1\n", errContains: "field extra not found"},
		{name: "unknown field in json", input: `{"secrets": {}, "extra": 1}`, errContains: "field extra not found"},
		{name: "unknown entry field", input: "secrets:\n  X:\n    source: aws_ssm\n    ref: /x\n    extra: true\n", errContains: "field extra not found"},
		{name: "trailing document", input: "secrets: {}\n---\nsecrets: {}\n", errContains: "multiple YAML documents"},

		{name: "empty env name", input: `{"secrets": {"": {"source": "aws_ssm", "ref": "/x"}}}`, errContains: "invalid environment variable name"},
		{name: "env name starts with digit", input: `{"secrets": {"1SECRET": {"source": "aws_ssm", "ref": "/x"}}}`, errContains: "invalid environment variable name"},
		{name: "env name contains equals", input: `{"secrets": {"BAD=NAME": {"source": "aws_ssm", "ref": "/x"}}}`, errContains: "invalid environment variable name"},
		{name: "env name contains shell metacharacter", input: `{"secrets": {"BAD;NAME": {"source": "aws_ssm", "ref": "/x"}}}`, errContains: "invalid environment variable name"},

		{name: "missing source", input: `{"secrets": {"X": {"ref": "/x"}}}`, errContains: `empty source for environment variable "X"`},
		{name: "invalid source", input: `{"secrets": {"X": {"source": "custom-provider", "ref": "/x"}}}`, errContains: "invalid source"},
		{name: "uppercase source", input: `{"secrets": {"X": {"source": "AWS_SSM", "ref": "/x"}}}`, errContains: "invalid source"},
		{name: "source validator rejects the source", input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "/x"}}}`, opts: []LoadOption{rejectSource}, errContains: "source rejected"},

		{name: "missing ref", input: `{"secrets": {"X": {"source": "aws_ssm"}}}`, errContains: `empty ref for environment variable "X"`},
		{name: "missing variable", input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "/app/{{.STAGE}}/db"}}}`, errContains: `map has no entry for key "STAGE"`},
		{name: "malformed placeholder", input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "/app/{{.STAGE"}}}`, opts: []LoadOption{stageProd}, errContains: "unclosed action"},
		{name: "empty rendered ref", input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "{{.REF}}"}}}`, opts: []LoadOption{WithVars(map[string]string{"REF": ""})}, errContains: `empty ref for environment variable "X"`},
		{name: "whitespace rendered ref", input: `{"secrets": {"X": {"source": "aws_ssm", "ref": "{{.REF}}"}}}`, opts: []LoadOption{WithVars(map[string]string{"REF": " "})}, errContains: `empty ref for environment variable "X"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(strings.NewReader(tt.input), tt.opts...)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// Errors from the source validator and from ref templates are produced outside
// Load, so Load has to add which entry they belong to.
func TestLoad_ErrorsNameTheEnvironmentVariable(t *testing.T) {
	errRejected := errors.New("source rejected")

	t.Run("source validator error", func(t *testing.T) {
		_, err := Load(
			strings.NewReader(`{"secrets": {"API_KEY": {"source": "aws_ssm", "ref": "/x"}}}`),
			WithSourceValidator(func(string) error { return errRejected }),
		)

		require.ErrorIs(t, err, errRejected)
		assert.Contains(t, err.Error(), `environment variable "API_KEY"`)
	})

	t.Run("ref template error", func(t *testing.T) {
		_, err := Load(strings.NewReader(`{"secrets": {"API_KEY": {"source": "aws_ssm", "ref": "/app/{{.STAGE}}/db"}}}`))

		require.Error(t, err)
		assert.Contains(t, err.Error(), `ref for environment variable "API_KEY"`)
	})
}

// Template data comes only from WithVars: a ref must not pick up a value from
// the process environment.
func TestLoad_DoesNotReadVarsFromEnvironment(t *testing.T) {
	t.Setenv("STAGE", "prod")

	for name, opts := range map[string][]LoadOption{
		"no vars":    nil,
		"empty vars": {WithVars(map[string]string{})},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(strings.NewReader(`{"secrets": {"X": {"source": "aws_ssm", "ref": "/app/{{.STAGE}}/db"}}}`), opts...)

			require.Error(t, err)
			assert.Contains(t, err.Error(), `map has no entry for key "STAGE"`)
		})
	}
}
