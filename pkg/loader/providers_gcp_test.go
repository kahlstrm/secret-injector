//go:build gcp

package loader

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry_DefaultSourcesIncludeGCP(t *testing.T) {
	reg := Default(nil)

	assert.Equal(t,
		[]string{"aws_secretsmanager", "aws_ssm", "gcp_secretmanager"},
		reg.Sources())
	require.NoError(t, reg.ValidateSource("gcp_secretmanager"))
}
