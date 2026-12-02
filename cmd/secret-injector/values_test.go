package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckEnvFormat(t *testing.T) {
	tests := []struct {
		name    string
		values  map[string]string
		wantErr string
	}{
		{name: "no values", values: map[string]string{}},
		{name: "single-line values", values: map[string]string{"A": "plain", "B": "with space = and 'quotes'", "C": ""}},
		{
			name:    "line feed would add an assignment",
			values:  map[string]string{"A": "first\nINJECTED=second"},
			wantErr: "cannot print A in env format",
		},
		{
			name:    "carriage return",
			values:  map[string]string{"A": "first\rINJECTED=second"},
			wantErr: "cannot print A in env format",
		},
		{
			name:    "trailing line feed",
			values:  map[string]string{"A": "value\n"},
			wantErr: "cannot print A in env format",
		},
		{
			name:    "names every offender in order",
			values:  map[string]string{"Z": "a\nb", "OK": "fine", "B": "c\nd"},
			wantErr: "cannot print B, Z in env format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkEnvFormat(tt.values)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckEnvFormat_ErrorOmitsValues(t *testing.T) {
	err := checkEnvFormat(map[string]string{"A": "secret-first-line\nsecret-second-line"})

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-first-line")
	assert.NotContains(t, err.Error(), "secret-second-line")
}

// The check runs before the first line is written: a partial listing would look
// complete to whatever reads it.
func TestFetchCmd_EnvFormatRefusesMultiLineValue(t *testing.T) {
	const configJSON = `{"secrets":{` +
		`"A_PLAIN":{"source":"fake","ref":"/remote/plain"},` +
		`"B_MULTI":{"source":"fake","ref":"/remote/multi"}}}`
	remote := map[string]string{"/remote/plain": "one", "/remote/multi": "first\nINJECTED=second"}

	t.Run("env", func(t *testing.T) {
		provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}

		stdout, _, err := runCommand(newFakeFetchCmd(provider), "fetch", "--config", configJSON)

		require.ErrorContains(t, err, "cannot print B_MULTI in env format")
		assert.NotContains(t, err.Error(), "INJECTED")
		assert.Empty(t, stdout)
	})

	t.Run("export still prints it", func(t *testing.T) {
		provider := &fakeProvider{source: "fake", resolver: &fakeResolver{values: remote}}

		stdout, _, err := runCommand(newFakeFetchCmd(provider), "fetch", "--config", configJSON, "--format=export")

		require.NoError(t, err)
		assert.Equal(t, "export A_PLAIN='one'\nexport B_MULTI='first\nINJECTED=second'\n", stdout)
	})
}
