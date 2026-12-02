//go:build integration

package ssm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kahlstrm/secret-injector/internal/testutil"
	"github.com/kahlstrm/secret-injector/internal/testutil/resolvercontract"
)

type batchFailingClient struct {
	ssmClient
}

func (c batchFailingClient) GetParameters(context.Context, *awsssm.GetParametersInput, ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error) {
	return nil, errors.New("forced batch failure")
}

// oneBatchFailingClient fails only the GetParameters batch that holds failingRef.
type oneBatchFailingClient struct {
	ssmClient
	failingRef string
}

func (c oneBatchFailingClient) GetParameters(ctx context.Context, in *awsssm.GetParametersInput, optFns ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error) {
	if slices.Contains(in.Names, c.failingRef) {
		return nil, errors.New("forced batch failure")
	}
	return c.ssmClient.GetParameters(ctx, in, optFns...)
}

func TestIntegration_SSMResolverContract(t *testing.T) {
	ctx := context.Background()
	ls := testutil.MustSetupLocalStack(t, ctx)
	cfg := ls.MustAWSConfig(t, ctx)
	client := awsssm.NewFromConfig(cfg)

	// Enough refs for three GetParameters batches, which run concurrently.
	const refCount = 2*ssmBatchMax + 5
	values := make(map[string]string, refCount)
	for i := range refCount {
		values[fmt.Sprintf("/it/resolver-contract/p%02d", i)] = fmt.Sprintf("value-%d", i)
	}
	for ref, value := range values {
		_, err := client.PutParameter(ctx, &awsssm.PutParameterInput{
			Name:      aws.String(ref),
			Type:      ssmtypes.ParameterTypeString,
			Value:     aws.String(value),
			Overwrite: aws.Bool(true),
		})
		require.NoError(t, err)
	}

	resolvercontract.Run(t, resolvercontract.Fixture{
		Resolve:         NewResolverFromAWSConfig(cfg, nil).Resolve,
		FallbackResolve: NewResolver(batchFailingClient{ssmClient: client}, nil).Resolve,
		Values:          values,
		MissingRef:      "/it/resolver-contract/missing",
	})

	t.Run("falls back when one of several batches fails", func(t *testing.T) {
		var warnings []string
		warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }
		failing := oneBatchFailingClient{ssmClient: client, failingRef: "/it/resolver-contract/p00"}
		refs := slices.Collect(maps.Keys(values))

		actual, err := NewResolver(failing, warn).Resolve(t.Context(), refs)

		require.NoError(t, err)
		assert.Equal(t, values, actual)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "forced batch failure")
	})

	// A response reports the bare parameter name, so refs that select versions
	// or labels of one parameter, or name it by ARN, must not overwrite each other.
	t.Run("resolves refs to one parameter separately", func(t *testing.T) {
		const name = "/it/resolver-contract/versioned"
		var arn string
		for _, value := range []string{"version-1", "version-2", "version-3"} {
			_, err := client.PutParameter(ctx, &awsssm.PutParameterInput{
				Name:      aws.String(name),
				Type:      ssmtypes.ParameterTypeSecureString,
				Value:     aws.String(value),
				Overwrite: aws.Bool(true),
			})
			require.NoError(t, err)
		}
		_, err := client.LabelParameterVersion(ctx, &awsssm.LabelParameterVersionInput{
			Name:             aws.String(name),
			ParameterVersion: aws.Int64(2),
			Labels:           []string{"stable"},
		})
		require.NoError(t, err)
		current, err := client.GetParameter(ctx, &awsssm.GetParameterInput{Name: aws.String(name)})
		require.NoError(t, err)
		arn = aws.ToString(current.Parameter.ARN)
		require.NotEmpty(t, arn)

		want := map[string]string{
			name:             "version-3",
			name + ":1":      "version-1",
			name + ":stable": "version-2",
			arn:              "version-3",
			arn + ":2":       "version-2",
		}
		refs := append(slices.Collect(maps.Keys(want)), name+":99", name+":nolabel")

		paths := map[string]resolvercontract.ResolveFunc{
			"default":  NewResolverFromAWSConfig(cfg, nil).Resolve,
			"fallback": NewResolver(batchFailingClient{ssmClient: client}, nil).Resolve,
		}
		for path, resolve := range paths {
			t.Run(path, func(t *testing.T) {
				actual, err := resolve(t.Context(), refs)

				require.NoError(t, err)
				assert.Equal(t, want, actual)
			})
		}
	})
}
