//go:build !gcp

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

// variantSources lists the sources this build links, sorted as the registry
// reports them.
var variantSources = []string{"aws_secretsmanager", "aws_ssm"}

// A config written for the gcp variant must fail validation here with an error
// that names the backends this binary was built with.
func TestValidateCmd_RejectsGCPSourceWithoutTag(t *testing.T) {
	_, _, err := runCommand(validateCmd(),
		"validate",
		"--config", `{"secrets":{"X":{"source":"gcp_secretmanager","ref":"some-ref"}}}`,
	)

	require.ErrorIs(t, err, loader.ErrUnknownSource)
	assert.Contains(t, err.Error(),
		`unknown source "gcp_secretmanager": supported sources are 'aws_secretsmanager', 'aws_ssm'`)
}

func TestBackendFlags_OmitGCPWithoutTag(t *testing.T) {
	for _, flag := range backendFlags() {
		for _, name := range flag.Names() {
			assert.NotContains(t, name, "gcp")
		}
	}
}
