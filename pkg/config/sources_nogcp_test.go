//go:build !gcp

package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoad_DefaultValidatorRejectsGCPSourceWithoutTag(t *testing.T) {
	_, err := Load(strings.NewReader(`{"secrets":{"X":{"source":"gcp_secretmanager","ref":"x"}}}`))

	require.EqualError(t, err,
		`environment variable "X": unsupported source "gcp_secretmanager": supported sources are 'aws_ssm', 'aws_secretsmanager'`)
}
