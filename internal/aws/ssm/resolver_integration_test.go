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
}
