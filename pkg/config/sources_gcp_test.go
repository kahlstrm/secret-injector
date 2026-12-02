//go:build gcp

package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoad_DefaultValidatorAcceptsGCPSource(t *testing.T) {
	_, err := Load(strings.NewReader(`{"secrets":{"X":{"source":"gcp_secretmanager","ref":"x"}}}`))

	require.NoError(t, err)
}
