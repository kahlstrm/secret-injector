//go:build integration && !gcp

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// variantBuildTags builds the CLI binary under test with the tags this test
// binary was compiled with.
const variantBuildTags = ""

// Picking the wrong variant surfaces at config validation, so the default
// binary has to say which backends it carries, and must not accept flags for a
// backend it does not link.
func TestIntegration_DefaultVariantRejectsGCP(t *testing.T) {
	configJSON := `{"secrets":{"FROM_GSM":{"source":"gcp_secretmanager","ref":"validate-gsm"}}}`

	t.Run("source", func(t *testing.T) {
		for _, command := range [][]string{
			{"validate", "--config", configJSON},
			{"fetch", "--config", configJSON},
			{"exec", "--config", configJSON, "--", "echo", "should-not-print"},
		} {
			t.Run(command[0], func(t *testing.T) {
				stdout, stderr, err := runBinary(t, nil, command...)

				require.Error(t, err)
				assert.Contains(t, stderr,
					`unknown source "gcp_secretmanager": supported sources are 'aws_secretsmanager', 'aws_ssm'`)
				assert.Empty(t, stdout)
			})
		}
	})

	t.Run("flag", func(t *testing.T) {
		_, stderr, err := runBinary(t, nil, "fetch", "--gcp-project", "my-project", "--config", `{"secrets":{}}`)

		require.Error(t, err)
		assert.Contains(t, stderr, "gcp-project")
	})
}
