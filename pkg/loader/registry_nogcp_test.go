//go:build !gcp

package loader

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry_DefaultSourcesOmitGCP(t *testing.T) {
	reg := Default(nil)

	assert.Equal(t, []string{"aws_secretsmanager", "aws_ssm"}, reg.Sources())

	// The message is how a user learns they picked the wrong variant, so it
	// has to name the backends this build does carry.
	err := reg.ValidateSource("gcp_secretmanager")
	require.ErrorIs(t, err, ErrUnknownSource)
	assert.EqualError(t, err,
		`unknown source "gcp_secretmanager": supported sources are 'aws_secretsmanager', 'aws_ssm'`)
}
