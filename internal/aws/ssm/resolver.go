package ssm

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"golang.org/x/sync/errgroup"

	awsconfig "github.com/kahlstrm/secret-injector/internal/aws/config"
)

// ssmClient describes the subset of AWS SSM API we use.
type ssmClient interface {
	GetParameters(ctx context.Context, params *awsssm.GetParametersInput, optFns ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error)
	GetParameter(ctx context.Context, params *awsssm.GetParameterInput, optFns ...func(*awsssm.Options)) (*awsssm.GetParameterOutput, error)
}

// Resolver resolves refs from AWS SSM.
// It prefers batched GetParameters, fetching batches concurrently, and falls
// back to per-name GetParameter when a batch call fails (e.g., due to
// permissions). If the fallback succeeds, an optional onWarning callback is
// invoked.
type Resolver struct {
	client    ssmClient
	onWarning func(context.Context, string)
}

// GetParameters supports up to 10 names per call
// https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameters.html#API_GetParameters_RequestParameters
const ssmBatchMax = 10

// ssmBatchConcurrency bounds how many GetParameters calls are in flight at once.
const ssmBatchConcurrency = 4

// NewResolver constructs an SSM resolver with an injected client.
// onWarning is optional and may be nil. The client's errors are returned and
// printed as they are; only the client NewResolverFromAWSConfig builds keeps
// what a credential source answered out of them.
func NewResolver(client ssmClient, onWarning func(context.Context, string)) *Resolver {
	return &Resolver{client: client, onWarning: onWarning}
}

// NewResolverFromAWSConfig constructs an SSM resolver from shared AWS SDK
// config. Its client's errors from getting credentials are safe to print.
func NewResolverFromAWSConfig(cfg aws.Config, onWarning func(context.Context, string)) *Resolver {
	client := awsssm.NewFromConfig(cfg, func(options *awsssm.Options) {
		options.APIOptions = append(options.APIOptions, awsconfig.RedactCredentialErrors)
	})
	return &Resolver{client: client, onWarning: onWarning}
}

// Resolve implements batch-first secret resolution for SSM.
func (r *Resolver) Resolve(ctx context.Context, refs []string) (map[string]string, error) {
	// Ensure unique, deterministic refs
	unique := slices.Compact(slices.Sorted(slices.Values(refs)))

	// First attempt: batched GetParameters
	values, batchErr := r.resolveBatched(ctx, unique)
	if batchErr == nil {
		return values, nil
	}

	// Fallback: per-name GetParameter
	return r.resolveEach(ctx, unique, batchErr)
}

// resolveEach fetches refs one GetParameter at a time after the batch call
// failed with batchErr. It tries every ref, returns the first failure, and
// warns about the fallback only when there was none.
func (r *Resolver) resolveEach(ctx context.Context, refs []string, batchErr error) (map[string]string, error) {
	values := make(map[string]string, len(refs))
	var firstErr error
	for _, ref := range refs {
		out, err := r.client.GetParameter(ctx, &awsssm.GetParameterInput{
			Name:           &ref,
			WithDecryption: aws.Bool(true),
		})
		if err != nil {
			if !isParameterNotFound(err) && firstErr == nil {
				firstErr = fmt.Errorf("fallback GetParameter failed for %q: %w (batch error: %v)", ref, err, batchErr)
			}
			continue
		}
		if out.Parameter == nil || out.Parameter.Value == nil {
			continue
		}
		values[ref] = aws.ToString(out.Parameter.Value)
	}
	if firstErr != nil {
		return nil, firstErr
	}

	if r.onWarning != nil {
		r.onWarning(ctx, fmt.Sprintf("GetParameters batch failed: %v; fell back to per-name requests", batchErr))
	}
	return values, nil
}

// resolveBatched fetches refs in concurrent GetParameters batches. The first
// batch error cancels the batches still in flight, skips the ones not yet
// started, and is returned.
func (r *Resolver) resolveBatched(ctx context.Context, refs []string) (map[string]string, error) {
	chunks := batchRefs(refs)
	// Each batch writes only its own slot, so results need no lock and merge
	// in the same order however the batches interleave.
	results := make([][]ssmtypes.Parameter, len(chunks))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(ssmBatchConcurrency)
	for i, chunk := range chunks {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			out, err := r.client.GetParameters(gctx, &awsssm.GetParametersInput{
				Names:          chunk,
				WithDecryption: aws.Bool(true),
			})
			if err != nil {
				return err
			}
			results[i] = out.Parameters
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	values := make(map[string]string, len(refs))
	for i, params := range results {
		if err := assignParameters(values, chunks[i], params); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// isParameterNotFound reports whether GetParameter failed because the parameter,
// or the version or label a ref selects, does not exist. A batch call reports
// both as invalid parameters instead of failing.
func isParameterNotFound(err error) bool {
	var notFound *ssmtypes.ParameterNotFound
	var versionNotFound *ssmtypes.ParameterVersionNotFound
	return errors.As(err, &notFound) || errors.As(err, &versionNotFound)
}
