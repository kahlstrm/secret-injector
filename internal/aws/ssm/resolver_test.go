package ssm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSSMClient implements ssmClient for testing.
type fakeSSMClient struct {
	// Preconfigured behavior/values
	values             map[string]string
	getParametersError error
	getParameterErrors map[string]error
	// onGetParameters, when set, runs after a batch call is recorded and may
	// block or fail it.
	onGetParameters func(ctx context.Context, names []string) error

	// Call records, guarded by mu since batches run concurrently
	mu                 sync.Mutex
	getParametersCalls [][]string
	getParameterCalls  []string
}

func (f *fakeSSMClient) GetParameters(ctx context.Context, in *awsssm.GetParametersInput, _ ...func(*awsssm.Options)) (*awsssm.GetParametersOutput, error) {
	// record a copy of the names slice
	names := append([]string(nil), in.Names...)
	f.mu.Lock()
	f.getParametersCalls = append(f.getParametersCalls, names)
	f.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.getParametersError != nil {
		return nil, f.getParametersError
	}
	if f.onGetParameters != nil {
		if err := f.onGetParameters(ctx, names); err != nil {
			return nil, err
		}
	}

	out := &awsssm.GetParametersOutput{}
	for _, n := range in.Names {
		if v, ok := f.values[n]; ok {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(n), Value: aws.String(v)})
		}
	}
	return out, nil
}

func (f *fakeSSMClient) GetParameter(ctx context.Context, in *awsssm.GetParameterInput, _ ...func(*awsssm.Options)) (*awsssm.GetParameterOutput, error) {
	name := aws.ToString(in.Name)
	f.mu.Lock()
	f.getParameterCalls = append(f.getParameterCalls, name)
	f.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err, ok := f.getParameterErrors[name]; ok {
		return nil, err
	}
	v, ok := f.values[name]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{Message: aws.String("not found")}
	}
	return &awsssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(v)}}, nil
}

// numberedRefs returns n refs in sorted order and a value for each.
func numberedRefs(n int) ([]string, map[string]string) {
	refs := make([]string, n)
	values := make(map[string]string, n)
	for i := range n {
		refs[i] = fmt.Sprintf("/p%02d", i)
		values[refs[i]] = "v" + strconv.Itoa(i)
	}
	return refs, values
}

func TestSSMResolver_BatchChunkingSizes(t *testing.T) {
	// 23 refs -> 10, 10, 3 batch calls
	refs, values := numberedRefs(23)

	fake := &fakeSSMClient{values: values}
	l := NewResolver(fake, nil)

	got, err := l.Resolve(context.Background(), refs)
	require.NoError(t, err)
	assert.Equal(t, values, got)

	// Exactly three batch calls with sizes 10, 10, 3; they run concurrently,
	// so the order they are recorded in is not fixed.
	assert.ElementsMatch(t, [][]string{refs[:10], refs[10:20], refs[20:]}, fake.getParametersCalls)

	// No fallback calls on success
	assert.Empty(t, fake.getParameterCalls)
}

func TestSSMResolver_BatchesRunConcurrentlyUpToLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Two batches more than may be in flight at once.
		refs, values := numberedRefs((ssmBatchConcurrency + 2) * ssmBatchMax)

		release := make(chan struct{})
		var mu sync.Mutex
		inFlight, peak := 0, 0
		fake := &fakeSSMClient{values: values, onGetParameters: func(context.Context, []string) error {
			mu.Lock()
			inFlight++
			peak = max(peak, inFlight)
			mu.Unlock()

			<-release

			mu.Lock()
			inFlight--
			mu.Unlock()
			return nil
		}}
		l := NewResolver(fake, nil)

		var got map[string]string
		var err error
		go func() { got, err = l.Resolve(t.Context(), refs) }()

		// Every goroutine is now blocked: the batches in flight on release,
		// and Resolve on starting the next one.
		synctest.Wait()
		assert.Equal(t, ssmBatchConcurrency, inFlight)

		close(release)
		synctest.Wait()

		require.NoError(t, err)
		assert.Equal(t, values, got)
		assert.Equal(t, ssmBatchConcurrency, peak)
		assert.Len(t, fake.getParametersCalls, ssmBatchConcurrency+2)
		assert.Empty(t, fake.getParameterCalls)
	})
}

func TestSSMResolver_BatchErrorCancelsOtherBatchesAndFallsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Two batches more than may be in flight at once, so two have not
		// started when the second batch fails.
		refs, values := numberedRefs((ssmBatchConcurrency + 2) * ssmBatchMax)
		failingRef := refs[ssmBatchMax]

		fail := make(chan struct{})
		var mu sync.Mutex
		cancelled := 0
		fake := &fakeSSMClient{values: values, onGetParameters: func(ctx context.Context, names []string) error {
			if slices.Contains(names, failingRef) {
				<-fail
				return errors.New("access denied")
			}
			<-ctx.Done()
			mu.Lock()
			cancelled++
			mu.Unlock()
			return ctx.Err()
		}}

		var warnings []string
		warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }
		l := NewResolver(fake, warn)

		var got map[string]string
		var err error
		go func() { got, err = l.Resolve(t.Context(), refs) }()

		synctest.Wait()
		close(fail)
		synctest.Wait()

		// The fallback resolves every ref, in order, on a live context.
		require.NoError(t, err)
		assert.Equal(t, values, got)
		assert.Equal(t, refs, fake.getParameterCalls)

		// The batches in flight were cancelled and the rest never started.
		assert.Equal(t, ssmBatchConcurrency-1, cancelled)
		assert.Len(t, fake.getParametersCalls, ssmBatchConcurrency)

		// The warning reports the failure, not the cancellations it caused.
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "access denied")
	})
}

func TestSSMResolver_CancelledContextReturnsError(t *testing.T) {
	refs, values := numberedRefs(23)
	fake := &fakeSSMClient{values: values}
	l := NewResolver(fake, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got, err := l.Resolve(ctx, refs)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, got)
}

func TestSSMResolver_FallbackOnBatchError_WarnsAndSucceeds(t *testing.T) {
	refs := []string{"/a", "/b", "/c", "/d", "/e"}
	values := map[string]string{"/a": "va", "/b": "vb", "/c": "vc", "/d": "vd", "/e": "ve"}
	fake := &fakeSSMClient{values: values, getParametersError: errors.New("access denied")}

	var warnings []string
	warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }
	l := NewResolver(fake, warn)

	got, err := l.Resolve(context.Background(), refs)
	require.NoError(t, err)
	require.Len(t, got, len(refs))

	// One failed batch attempt (all refs were in the first chunk since n<10)
	require.Len(t, fake.getParametersCalls, 1)
	assert.Len(t, fake.getParametersCalls[0], len(refs))

	// Fallback called for each ref
	assert.Len(t, fake.getParameterCalls, len(refs))
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "GetParameters batch failed")
}

func TestSSMResolver_FallbackTreatsParameterNotFoundAsMissing(t *testing.T) {
	fake := &fakeSSMClient{
		values:             map[string]string{"/present": "value"},
		getParametersError: errors.New("batch unavailable"),
	}
	l := NewResolver(fake, nil)

	got, err := l.Resolve(context.Background(), []string{"/present", "/missing"})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"/present": "value"}, got)
}

func TestSSMResolver_BatchSuccessButMissingValue(t *testing.T) {
	refs := []string{"/present", "/missing"}
	fake := &fakeSSMClient{values: map[string]string{"/present": "x"}}
	l := NewResolver(fake, nil)

	got, err := l.Resolve(context.Background(), refs)
	require.NoError(t, err)
	// Only present values are included; missing is handled by the caller layer.
	assert.Equal(t, map[string]string{"/present": "x"}, got)
}

func TestSSMResolver_FallbackFailureReturnsError(t *testing.T) {
	fake := &fakeSSMClient{
		getParametersError: errors.New("batch unavailable"),
		getParameterErrors: map[string]error{"/a": errors.New("boom")},
	}
	l := NewResolver(fake, nil)

	_, err := l.Resolve(context.Background(), []string{"/a"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "fallback GetParameter failed")
	assert.Contains(t, err.Error(), "batch error")
}

// The client the resolver builds must not repeat what a credential source
// answered: the SDK's errors quote it.
func TestSSMResolver_FromAWSConfigDropsCredentialErrorText(t *testing.T) {
	const marker = "CREDENTIAL-SOURCE-MARKER"
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("response: " + marker)
		}),
	}

	_, err := NewResolverFromAWSConfig(cfg, nil).Resolve(t.Context(), []string{"/a"})

	require.ErrorContains(t, err, "could not get AWS credentials")
	assert.NotContains(t, err.Error(), marker)
}
