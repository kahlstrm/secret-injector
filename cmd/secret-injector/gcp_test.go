//go:build gcp

package main

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/loader"
)

// variantSources lists the sources this build links, sorted as the registry
// reports them.
var variantSources = []string{"aws_secretsmanager", "aws_ssm", "gcp_secretmanager"}

func TestGCPOptions(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		args    []string
		wantGCP loader.GCPOptions
	}{
		{name: "empty", wantGCP: loader.GCPOptions{}},
		{
			name:    "injector environment variables",
			env:     map[string]string{"SECRET_INJECTOR_GCP_PROJECT": "from-injector"},
			wantGCP: loader.GCPOptions{Project: "from-injector"},
		},
		{
			name:    "google convention is honoured",
			env:     map[string]string{"GOOGLE_CLOUD_PROJECT": "from-google"},
			wantGCP: loader.GCPOptions{Project: "from-google"},
		},
		{
			name: "injector variable wins over the google convention",
			env: map[string]string{
				"SECRET_INJECTOR_GCP_PROJECT": "from-injector",
				"GOOGLE_CLOUD_PROJECT":        "from-google",
			},
			wantGCP: loader.GCPOptions{Project: "from-injector"},
		},
		{
			name: "flag wins over both",
			env: map[string]string{
				"SECRET_INJECTOR_GCP_PROJECT": "from-injector",
				"GOOGLE_CLOUD_PROJECT":        "from-google",
			},
			args:    []string{"--gcp-project", "from-flag"},
			wantGCP: loader.GCPOptions{Project: "from-flag"},
		},
		{
			name:    "credentials file from the environment",
			env:     map[string]string{"SECRET_INJECTOR_GCP_CREDENTIALS_FILE": "/keys/sa.json"},
			wantGCP: loader.GCPOptions{CredentialsFile: "/keys/sa.json"},
		},
		{
			name: "an empty injector variable shadows the google convention",
			env: map[string]string{
				"SECRET_INJECTOR_GCP_PROJECT": "",
				"GOOGLE_CLOUD_PROJECT":        "from-google",
			},
			wantGCP: loader.GCPOptions{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// urfave/cli treats a present-but-empty variable as set, which would
			// shadow later sources.
			for _, name := range []string{
				"SECRET_INJECTOR_GCP_PROJECT",
				"SECRET_INJECTOR_GCP_CREDENTIALS_FILE",
				"GOOGLE_CLOUD_PROJECT",
			} {
				t.Setenv(name, "")
				require.NoError(t, os.Unsetenv(name))
			}
			for name, value := range tt.env {
				t.Setenv(name, value)
			}

			var got loader.GCPOptions
			cmd := &cli.Command{
				Flags: gcpFlags(),
				Action: func(_ context.Context, command *cli.Command) error {
					got = gcpOptions(command)
					return nil
				},
			}
			err := cmd.Run(context.Background(), append([]string{"app"}, tt.args...))
			require.NoError(t, err)
			assert.Equal(t, tt.wantGCP, got)
		})
	}
}
