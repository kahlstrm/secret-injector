package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kahlstrm/secret-injector/pkg/config"
)

func TestWithoutEnv(t *testing.T) {
	current := []string{"KEEP=1", "DROP=2", "DROP_NOT=3", "EMPTY=", "WITH_EQUALS=a=b"}

	assert.Equal(t, current, withoutEnv(current, nil))
	assert.Equal(t, []string{"KEEP=1", "DROP_NOT=3", "EMPTY="}, withoutEnv(current, []string{"DROP", "WITH_EQUALS", "ABSENT"}))
	assert.Equal(t, []string{"KEEP=1", "DROP=2", "DROP_NOT=3", "EMPTY=", "WITH_EQUALS=a=b"}, current, "the input must not be modified")
}

func TestCheckUnsetNames(t *testing.T) {
	require.NoError(t, checkUnsetNames(nil))
	require.NoError(t, checkUnsetNames([]string{"AWS_ACCESS_KEY_ID", "lower_case"}))
	for _, name := range []string{"", "A=B", "=", "A\x00"} {
		assert.Error(t, checkUnsetNames([]string{"FINE", name}), "%q", name)
	}
}

func TestInheritedOptional(t *testing.T) {
	configured := config.Secrets{
		"REQUIRED":          {Source: "fake", Ref: "/r"},
		"OPTIONAL_RESOLVED": {Source: "fake", Ref: "/o1", Optional: true},
		"OPTIONAL_SET_B":    {Source: "fake", Ref: "/o2", Optional: true},
		"OPTIONAL_SET_A":    {Source: "fake", Ref: "/o3", Optional: true},
		"OPTIONAL_EMPTY":    {Source: "fake", Ref: "/o4", Optional: true},
		"OPTIONAL_ABSENT":   {Source: "fake", Ref: "/o5", Optional: true},
	}
	resolved := map[string]string{"REQUIRED": "r", "OPTIONAL_RESOLVED": "o"}
	inherited := []string{
		"REQUIRED=old", "OPTIONAL_RESOLVED=old", "OPTIONAL_SET_B=old", "OPTIONAL_SET_A=old", "OPTIONAL_EMPTY=", "UNRELATED=x",
	}

	assert.Equal(t, []string{"OPTIONAL_SET_A", "OPTIONAL_SET_B"}, inheritedOptional(configured, resolved, inherited))
	assert.Empty(t, inheritedOptional(configured, resolved, nil))
}

func TestExecCmd_Unset(t *testing.T) {
	const configJSON = `{"secrets":{` +
		`"UNSET_RESOLVED":{"source":"fake","ref":"/remote/resolved"},` +
		`"UNSET_OPTIONAL":{"source":"fake","ref":"/remote/missing","optional":true}}}`
	remote := map[string]string{"/remote/resolved": "remote-resolved"}

	tests := []struct {
		name        string
		flags       []string
		wantEnv     map[string]string
		wantAbsent  []string
		wantWarning string
		noWarning   string
	}{
		{
			name:        "without the flag the inherited environment is passed on",
			wantEnv:     map[string]string{"UNSET_RESOLVED": "remote-resolved", "UNSET_OPTIONAL": "inherited-optional", "UNSET_CREDENTIAL": "inherited-credential"},
			wantWarning: "the command keeps the inherited value of UNSET_OPTIONAL",
		},
		{
			name:       "removes an inherited variable",
			flags:      []string{"--unset", "UNSET_CREDENTIAL"},
			wantEnv:    map[string]string{"UNSET_RESOLVED": "remote-resolved", "UNSET_OPTIONAL": "inherited-optional"},
			wantAbsent: []string{"UNSET_CREDENTIAL"},
		},
		{
			name:       "removes the stale value of an unresolved optional secret",
			flags:      []string{"--unset", "UNSET_OPTIONAL"},
			wantEnv:    map[string]string{"UNSET_RESOLVED": "remote-resolved", "UNSET_CREDENTIAL": "inherited-credential"},
			wantAbsent: []string{"UNSET_OPTIONAL"},
			noWarning:  "keeps the inherited value",
		},
		{
			name:    "a resolved secret is still set under an unset name",
			flags:   []string{"--unset", "UNSET_RESOLVED"},
			wantEnv: map[string]string{"UNSET_RESOLVED": "remote-resolved"},
		},
		{
			name:    "keep-existing does not keep a variable that is being removed",
			flags:   []string{"--keep-existing", "--unset", "UNSET_RESOLVED"},
			wantEnv: map[string]string{"UNSET_RESOLVED": "remote-resolved"},
		},
		{
			name:      "keep-existing keeps an inherited optional value without a warning",
			flags:     []string{"--keep-existing"},
			wantEnv:   map[string]string{"UNSET_RESOLVED": "inherited-resolved", "UNSET_OPTIONAL": "inherited-optional"},
			noWarning: "keeps the inherited value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("UNSET_RESOLVED", "inherited-resolved")
			t.Setenv("UNSET_OPTIONAL", "inherited-optional")
			t.Setenv("UNSET_CREDENTIAL", "inherited-credential")

			result, err := runFakeExec(t, configJSON, remote, tt.flags...)

			require.NoError(t, err)
			require.Equal(t, 1, result.executed)
			for name, want := range tt.wantEnv {
				assert.Equal(t, want, result.env[name], name)
			}
			for _, name := range tt.wantAbsent {
				assert.NotContains(t, result.env, name)
			}
			if tt.wantWarning != "" {
				assert.Contains(t, result.stderr, tt.wantWarning)
			}
			if tt.noWarning != "" {
				assert.NotContains(t, result.stderr, tt.noWarning)
			}
			assert.NotContains(t, result.stderr, "inherited-optional", "warnings must not print values")
		})
	}
}

func TestExecCmd_UnsetRejectsInvalidName(t *testing.T) {
	result, err := runFakeExec(t, `{"secrets":{}}`, nil, "--unset", "TOKEN=pasted-secret-value")

	require.ErrorContains(t, err, "invalid --unset")
	assert.NotContains(t, err.Error(), "pasted-secret-value", "the rejected argument may hold a value")
	assert.Zero(t, result.executed)
}
