package ssm

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testARNPrefix = "arn:aws:ssm:us-east-1:000000000000:parameter"

// versionedSSMClient answers like the service: a response carries the bare
// parameter name and its ARN, never the ref that was sent.
type versionedSSMClient struct {
	// versions holds each parameter's values, oldest first.
	versions map[string][]string
	// labels maps a parameter's labels to one-based versions.
	labels map[string]map[string]int
	// reportSelector echoes the selector, as AWS does and LocalStack does not.
	reportSelector bool
	batchErr       error

	mu      sync.Mutex
	batches [][]string
}

// lookup resolves a ref the way the service does. ok is false when the
// parameter, version, or label does not exist.
func (c *versionedSSMClient) lookup(ref string) (param ssmtypes.Parameter, parameterExists, ok bool) {
	name := strings.TrimPrefix(strings.TrimSpace(ref), testARNPrefix)
	name, selector, hasSelector := strings.Cut(name, ":")
	versions, found := c.versions[name]
	if !found {
		return ssmtypes.Parameter{}, false, false
	}

	version := len(versions)
	if hasSelector {
		if number, err := strconv.Atoi(selector); err == nil {
			version = number
		} else if version, found = c.labels[name][selector]; !found {
			return ssmtypes.Parameter{}, true, false
		}
	}
	if version < 1 || version > len(versions) {
		return ssmtypes.Parameter{}, true, false
	}

	param = ssmtypes.Parameter{
		Name:    aws.String(name),
		ARN:     aws.String(testARNPrefix + name),
		Value:   aws.String(versions[version-1]),
		Version: int64(version),
	}
	if hasSelector && c.reportSelector {
		param.Selector = aws.String(":" + selector)
	}
	return param, true, true
}

func (c *versionedSSMClient) GetParameters(_ context.Context, in *awsssm.GetParametersInput, _ ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error) {
	c.mu.Lock()
	c.batches = append(c.batches, append([]string(nil), in.Names...))
	c.mu.Unlock()

	if c.batchErr != nil {
		return nil, c.batchErr
	}
	out := &awsssm.GetParametersOutput{}
	for _, ref := range in.Names {
		if param, _, ok := c.lookup(ref); ok {
			out.Parameters = append(out.Parameters, param)
		} else {
			out.InvalidParameters = append(out.InvalidParameters, ref)
		}
	}
	return out, nil
}

func (c *versionedSSMClient) GetParameter(_ context.Context, in *awsssm.GetParameterInput, _ ...func(*awsssm.Options)) (*awsssm.GetParameterOutput, error) {
	param, parameterExists, ok := c.lookup(aws.ToString(in.Name))
	switch {
	case ok:
		return &awsssm.GetParameterOutput{Parameter: &param}, nil
	case parameterExists:
		return nil, &ssmtypes.ParameterVersionNotFound{Message: aws.String("version not found")}
	default:
		return nil, &ssmtypes.ParameterNotFound{Message: aws.String("not found")}
	}
}

func newVersionedSSMClient() *versionedSSMClient {
	return &versionedSSMClient{
		versions: map[string][]string{
			"/app/key":   {"key-v1", "key-v2", "key-v3"},
			"/app/other": {"other-v1"},
			"bare":       {"bare-v1", "bare-v2"},
			// A parameter may be called like the prefix of an ARN.
			"arn": {"arn-v1", "arn-v2"},
		},
		labels: map[string]map[string]int{"/app/key": {"stable": 2}},
	}
}

func TestSSMResolver_RefsToOneParameterResolveSeparately(t *testing.T) {
	refs := []string{
		"/app/key",
		"/app/key:1",
		"/app/key:stable",
		testARNPrefix + "/app/key",
		testARNPrefix + "/app/key:1",
		"/app/other",
		"bare:1",
		"bare",
		// The service ignores the surrounding whitespace.
		" /app/key:2 ",
		"\t/app/other",
		"arn",
		"arn:1",
	}
	want := map[string]string{
		"/app/key":                   "key-v3",
		"/app/key:1":                 "key-v1",
		"/app/key:stable":            "key-v2",
		testARNPrefix + "/app/key":   "key-v3",
		testARNPrefix + "/app/key:1": "key-v1",
		"/app/other":                 "other-v1",
		"bare:1":                     "bare-v1",
		"bare":                       "bare-v2",
		" /app/key:2 ":               "key-v2",
		"\t/app/other":               "other-v1",
		"arn":                        "arn-v2",
		"arn:1":                      "arn-v1",
	}

	tests := []struct {
		name           string
		reportSelector bool
		batchErr       error
	}{
		{name: "batch, selector reported", reportSelector: true},
		{name: "batch, selector omitted"},
		{name: "fallback", batchErr: errors.New("forced batch failure")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newVersionedSSMClient()
			client.reportSelector = tt.reportSelector
			client.batchErr = tt.batchErr

			got, err := NewResolver(client, nil).Resolve(t.Context(), refs)

			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestSSMResolver_SelectorRefAloneResolves(t *testing.T) {
	for _, ref := range []string{"/app/key:1", "/app/key:stable", testARNPrefix + "/app/key", testARNPrefix + "/app/key:2"} {
		client := newVersionedSSMClient()

		got, err := NewResolver(client, nil).Resolve(t.Context(), []string{ref})

		require.NoError(t, err, ref)
		require.Contains(t, got, ref)
		assert.Len(t, client.batches, 1, "one ref needs one request: %s", ref)
	}
}

func TestSSMResolver_MissingVersionOrLabelIsOmitted(t *testing.T) {
	refs := []string{"/app/key:9", "/app/key:nolabel", "/app/missing:1", "/app/other"}

	for _, batchErr := range []error{nil, errors.New("forced batch failure")} {
		client := newVersionedSSMClient()
		client.batchErr = batchErr

		got, err := NewResolver(client, nil).Resolve(t.Context(), refs)

		require.NoError(t, err)
		assert.Equal(t, map[string]string{"/app/other": "other-v1"}, got)
	}
}

// A ref that is only a selector names no parameter. It must stay unresolved
// rather than pick up a parameter whose response leaves the ARN out.
func TestAssignParameters_SelectorWithoutNameMatchesNothing(t *testing.T) {
	values := map[string]string{}
	params := []ssmtypes.Parameter{{Name: aws.String("/a"), Value: aws.String("va")}}

	err := assignParameters(values, []string{":3", "/a"}, params)

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"/a": "va"}, values)
}

func TestBatchRefs(t *testing.T) {
	plain, _ := numberedRefs(ssmBatchMax + 2)

	tests := []struct {
		name string
		refs []string
		want [][]string
	}{
		{name: "none", refs: nil, want: nil},
		{name: "distinct parameters fill batches in order", refs: plain, want: [][]string{plain[:ssmBatchMax], plain[ssmBatchMax:]}},
		{
			name: "refs to one parameter are split",
			refs: []string{"/a", "/a:1", "/a:stable", "/b"},
			want: [][]string{{"/a", "/b"}, {"/a:1"}, {"/a:stable"}},
		},
		{
			name: "an ARN and its name are one parameter",
			refs: []string{"/a", testARNPrefix + "/a", testARNPrefix + "/a:2"},
			want: [][]string{{"/a"}, {testARNPrefix + "/a"}, {testARNPrefix + "/a:2"}},
		},
		{
			name: "an ARN cannot tell name from /name",
			refs: []string{"/name", "name"},
			want: [][]string{{"/name"}, {"name"}},
		},
		{
			name: "surrounding whitespace does not make another parameter",
			refs: []string{"/a:1", " /a:2 ", "\t/a", "/b "},
			want: [][]string{{"/a:1", "/b "}, {" /a:2 "}, {"\t/a"}},
		},
		{
			name: "a parameter called arn is not an ARN",
			refs: []string{"arn", "arn:1", "arn:aws:1"},
			want: [][]string{{"arn"}, {"arn:1"}, {"arn:aws:1"}},
		},
		{
			name: "an ARN of another service is not a parameter ARN",
			refs: []string{"arn:aws:s3:::parameter/a", "/a"},
			want: [][]string{{"arn:aws:s3:::parameter/a", "/a"}},
		},
		{
			name: "a shared name prefix is not the same parameter",
			refs: []string{"/a", "/a/b", "/ab"},
			want: [][]string{{"/a", "/a/b", "/ab"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, batchRefs(tt.refs))
		})
	}
}

// A parameter that answers no ref of its batch must not be dropped silently: the
// per-name fallback asks for each ref on its own and cannot be misattributed.
func TestSSMResolver_UnattributableBatchResponseFallsBack(t *testing.T) {
	client := &renamingSSMClient{fakeSSMClient: &fakeSSMClient{values: map[string]string{"/a": "va"}}}
	var warnings []string
	warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }

	got, err := NewResolver(client, warn).Resolve(t.Context(), []string{"/a"})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"/a": "va"}, got)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], errUnmatchedParameter.Error())
	assert.NotContains(t, warnings[0], "va")
}

// renamingSSMClient reports batch results under a name nobody asked for.
type renamingSSMClient struct {
	*fakeSSMClient
}

func (c *renamingSSMClient) GetParameters(ctx context.Context, in *awsssm.GetParametersInput, optFns ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error) {
	out, err := c.fakeSSMClient.GetParameters(ctx, in, optFns...)
	if err != nil {
		return nil, err
	}
	for i := range out.Parameters {
		out.Parameters[i].Name = aws.String("/unrelated")
	}
	return out, nil
}

// A response that pairs parameters and refs other than one-to-one means the
// service read the refs differently. Nothing of it is used: the per-name
// fallback asks for each ref on its own.
func TestSSMResolver_AmbiguousBatchResponseFallsBack(t *testing.T) {
	client := &duplicatingSSMClient{fakeSSMClient: &fakeSSMClient{values: map[string]string{"/a": "va", "/b": "vb"}}}
	var warnings []string
	warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }

	got, err := NewResolver(client, warn).Resolve(t.Context(), []string{"/a", "/b"})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"/a": "va", "/b": "vb"}, got)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], errAmbiguousParameter.Error())
	assert.NotContains(t, warnings[0], "va")
	assert.NotContains(t, warnings[0], "other-version")
}

// duplicatingSSMClient reports every batch result a second time with another
// value, as a service would that saw two refs where the caller saw one.
type duplicatingSSMClient struct {
	*fakeSSMClient
}

func (c *duplicatingSSMClient) GetParameters(ctx context.Context, in *awsssm.GetParametersInput, optFns ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error) {
	out, err := c.fakeSSMClient.GetParameters(ctx, in, optFns...)
	if err != nil {
		return nil, err
	}
	for _, p := range out.Parameters {
		out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: p.Name, Value: aws.String("other-version")})
	}
	return out, nil
}

func TestAssignParameters_RejectsResponsesThatAreNotOneToOne(t *testing.T) {
	tests := []struct {
		name      string
		requested []string
		params    []ssmtypes.Parameter
		wantErr   error
	}{
		{
			name:      "two parameters answer one ref",
			requested: []string{"/a", "/b"},
			params: []ssmtypes.Parameter{
				{Name: aws.String("/a"), Value: aws.String("first")},
				{Name: aws.String("/b"), Value: aws.String("vb")},
				{Name: aws.String("/a"), Value: aws.String("second")},
			},
			wantErr: errAmbiguousParameter,
		},
		{
			name:      "one parameter answers two refs",
			requested: []string{"/a", testARNPrefix + "/a"},
			params:    []ssmtypes.Parameter{{Name: aws.String("/a"), ARN: aws.String(testARNPrefix + "/a"), Value: aws.String("va")}},
			wantErr:   errAmbiguousParameter,
		},
		{
			name:      "a parameter answers no ref",
			requested: []string{"/a"},
			params:    []ssmtypes.Parameter{{Name: aws.String("/b"), Value: aws.String("vb")}},
			wantErr:   errUnmatchedParameter,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := map[string]string{}

			err := assignParameters(values, tt.requested, tt.params)

			require.ErrorIs(t, err, tt.wantErr)
			assert.Empty(t, values, "a rejected response must leave nothing behind")
		})
	}
}
