package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad_WithVars_RejectsRedirectingValues(t *testing.T) {
	const input = `{"secrets":{"A":{"source":"aws_ssm","ref":"/app/{{.STAGE}}/db"}}}`

	tests := []struct {
		name    string
		vars    map[string]string
		wantErr string
		wantRef string
	}{
		{name: "plain value", vars: map[string]string{"STAGE": "prod"}, wantRef: "/app/prod/db"},
		{name: "value with path segments", vars: map[string]string{"STAGE": "eu/prod"}, wantRef: "/app/eu/prod/db"},
		{name: "dots inside a segment", vars: map[string]string{"STAGE": "v1..2"}, wantRef: "/app/v1..2/db"},
		{name: "single dot segment", vars: map[string]string{"STAGE": "."}, wantRef: "/app/./db"},
		{name: "parent segment", vars: map[string]string{"STAGE": ".."}, wantErr: `invalid value for variable "STAGE"`},
		{name: "traversal out of the prefix", vars: map[string]string{"STAGE": "x/../../other"}, wantErr: `invalid value for variable "STAGE"`},
		{name: "trailing parent segment", vars: map[string]string{"STAGE": "x/.."}, wantErr: `invalid value for variable "STAGE"`},
		{name: "line feed", vars: map[string]string{"STAGE": "prod\nother"}, wantErr: `invalid value for variable "STAGE"`},
		{name: "NUL", vars: map[string]string{"STAGE": "prod\x00"}, wantErr: `invalid value for variable "STAGE"`},
		{
			name:    "unused variable is checked too",
			vars:    map[string]string{"STAGE": "prod", "UNUSED": "../x"},
			wantErr: `invalid value for variable "UNUSED"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(strings.NewReader(input), WithVars(tt.vars))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRef, cfg.Secrets["A"].Ref)
		})
	}
}

// A ref written in the configuration itself is the operator's own text and is
// not subject to the checks on substituted values.
func TestLoad_LiteralRefIsNotCheckedAsVariable(t *testing.T) {
	cfg, err := Load(strings.NewReader(`{"secrets":{"A":{"source":"aws_secretsmanager","ref":"team/../shared"}}}`))

	require.NoError(t, err)
	assert.Equal(t, "team/../shared", cfg.Secrets["A"].Ref)
}
