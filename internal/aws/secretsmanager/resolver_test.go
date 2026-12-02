package secretsmanager

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssecretsmanager "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSecretsManagerClient struct {
	values         map[string]string
	binaryValues   map[string][]byte
	batchErr       error
	batchOutput    *awssecretsmanager.BatchGetSecretValueOutput
	batchItemCodes map[string]string
	getErrors      map[string]error

	batchCalls [][]string
	getCalls   []string
}

func (f *fakeSecretsManagerClient) BatchGetSecretValue(_ context.Context, in *awssecretsmanager.BatchGetSecretValueInput, _ ...func(*awssecretsmanager.Options)) (*awssecretsmanager.BatchGetSecretValueOutput, error) {
	ids := append([]string(nil), in.SecretIdList...)
	f.batchCalls = append(f.batchCalls, ids)

	if f.batchErr != nil {
		return nil, f.batchErr
	}
	if f.batchOutput != nil {
		return f.batchOutput, nil
	}

	out := &awssecretsmanager.BatchGetSecretValueOutput{}
	notFoundCode := (&smtypes.ResourceNotFoundException{}).ErrorCode()

	for _, id := range in.SecretIdList {
		if code, ok := f.batchItemCodes[id]; ok {
			out.Errors = append(out.Errors, smtypes.APIErrorType{
				ErrorCode: aws.String(code),
				SecretId:  aws.String(id),
				Message:   aws.String("batch item failed"),
			})
			continue
		}

		if binary, ok := f.binaryValues[id]; ok {
			out.SecretValues = append(out.SecretValues, smtypes.SecretValueEntry{
				Name:         aws.String(id),
				SecretBinary: binary,
			})
			continue
		}

		if v, ok := f.values[id]; ok {
			out.SecretValues = append(out.SecretValues, smtypes.SecretValueEntry{
				Name:         aws.String(id),
				SecretString: aws.String(v),
			})
			continue
		}

		out.Errors = append(out.Errors, smtypes.APIErrorType{
			ErrorCode: aws.String(notFoundCode),
			SecretId:  aws.String(id),
			Message:   aws.String("not found"),
		})
	}

	return out, nil
}

func (f *fakeSecretsManagerClient) GetSecretValue(_ context.Context, in *awssecretsmanager.GetSecretValueInput, _ ...func(*awssecretsmanager.Options)) (*awssecretsmanager.GetSecretValueOutput, error) {
	id := aws.ToString(in.SecretId)
	f.getCalls = append(f.getCalls, id)

	if err, ok := f.getErrors[id]; ok {
		return nil, err
	}

	if binary, ok := f.binaryValues[id]; ok {
		return &awssecretsmanager.GetSecretValueOutput{SecretBinary: binary}, nil
	}

	if v, ok := f.values[id]; ok {
		return &awssecretsmanager.GetSecretValueOutput{SecretString: aws.String(v)}, nil
	}

	return nil, &smtypes.ResourceNotFoundException{Message: aws.String("not found")}
}

func TestSecretsManagerResolver_BatchChunkingSizes(t *testing.T) {
	refs := make([]string, 23)
	values := make(map[string]string, 23)
	for i := range 23 {
		refs[i] = fmt.Sprintf("secret-%02d", i)
		values[refs[i]] = "v" + strconv.Itoa(i)
	}

	fake := &fakeSecretsManagerClient{values: values}
	l := NewResolver(fake, nil)

	got, err := l.Resolve(context.Background(), refs)
	require.NoError(t, err)
	require.Len(t, got, len(refs))

	require.Len(t, fake.batchCalls, 2)
	assert.Len(t, fake.batchCalls[0], 20)
	assert.Len(t, fake.batchCalls[1], 3)
	assert.Empty(t, fake.getCalls)
}

func TestSecretsManagerResolver_FallbackOnBatchError_WarnsAndSucceeds(t *testing.T) {
	refs := []string{"a", "b", "c", "d", "e"}
	values := map[string]string{"a": "va", "b": "vb", "c": "vc", "d": "vd", "e": "ve"}
	fake := &fakeSecretsManagerClient{values: values, batchErr: errors.New("access denied")}

	var warnings []string
	warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }
	l := NewResolver(fake, warn)

	got, err := l.Resolve(context.Background(), refs)
	require.NoError(t, err)
	require.Len(t, got, len(refs))

	require.Len(t, fake.batchCalls, 1)
	assert.Len(t, fake.batchCalls[0], len(refs))
	assert.Len(t, fake.getCalls, len(refs))
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "BatchGetSecretValue failed")
}

func TestSecretsManagerResolver_FallbackOnBatchItemError_WarnsAndSucceeds(t *testing.T) {
	refs := []string{"a", "b"}
	values := map[string]string{"a": "va", "b": "vb"}
	fake := &fakeSecretsManagerClient{
		values:         values,
		batchItemCodes: map[string]string{"b": "AccessDeniedException"},
	}

	var warnings []string
	warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }
	l := NewResolver(fake, warn)

	got, err := l.Resolve(context.Background(), refs)

	require.NoError(t, err)
	assert.Equal(t, values, got)
	assert.Equal(t, refs, fake.getCalls)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "BatchGetSecretValue failed")
}

func TestSecretsManagerResolver_BatchSuccessButMissingValue(t *testing.T) {
	refs := []string{"present", "missing"}
	fake := &fakeSecretsManagerClient{values: map[string]string{"present": "x"}}
	l := NewResolver(fake, nil)

	got, err := l.Resolve(context.Background(), refs)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"present": "x"}, got)
}

func TestSecretsManagerResolver_BatchValidationErrorDoesNotFallBack(t *testing.T) {
	tests := []struct {
		name        string
		batchValues []smtypes.SecretValueEntry
		batchErrors []smtypes.APIErrorType
		wantError   string
	}{
		{
			name: "unrequested value",
			batchValues: []smtypes.SecretValueEntry{
				{Name: aws.String("unexpected"), SecretString: aws.String("value")},
			},
			wantError: "does not match requested refs",
		},
		{
			name: "unrequested value with item error",
			batchValues: []smtypes.SecretValueEntry{
				{Name: aws.String("unexpected"), SecretString: aws.String("value")},
			},
			batchErrors: []smtypes.APIErrorType{
				{ErrorCode: aws.String("AccessDeniedException"), SecretId: aws.String("requested")},
			},
			wantError: "does not match requested refs",
		},
		{
			name: "binary value",
			batchValues: []smtypes.SecretValueEntry{
				{Name: aws.String("requested"), SecretBinary: []byte{0x01}},
			},
			wantError: "only SecretString is supported",
		},
		{
			name: "neither string nor binary value",
			batchValues: []smtypes.SecretValueEntry{
				{Name: aws.String("requested")},
			},
			wantError: "returned no secret value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSecretsManagerClient{
				values: map[string]string{"requested": "fallback value"},
				batchOutput: &awssecretsmanager.BatchGetSecretValueOutput{
					SecretValues: tt.batchValues,
					Errors:       tt.batchErrors,
				},
			}

			_, err := NewResolver(fake, nil).Resolve(t.Context(), []string{"requested"})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
			assert.Empty(t, fake.getCalls)
		})
	}
}

// A batch value is keyed by the ref that asked for it, which may be the secret's
// name, its ARN, or its ARN without the suffix Secrets Manager generates.
func TestSecretsManagerResolver_BatchMatchesValuesToRequestedRefs(t *testing.T) {
	const partialARN = "arn:aws:secretsmanager:us-east-1:123456789012:secret:requested"
	const fullARN = partialARN + "-AbCdEf"

	tests := []struct {
		name      string
		ref       string
		entryName string
		entryARN  string
		wantError bool
	}{
		{name: "name", ref: "requested", entryName: "requested", entryARN: fullARN},
		{name: "full ARN", ref: fullARN, entryName: "requested", entryARN: fullARN},
		{name: "partial ARN", ref: partialARN, entryName: "requested", entryARN: fullARN},
		{
			// Seven trailing characters without the hyphen are part of another
			// secret's name, not a generated suffix.
			name:      "ARN prefix that is not a partial ARN",
			ref:       partialARN,
			entryName: "requested1234567",
			entryARN:  partialARN + "1234567",
			wantError: true,
		},
		{name: "ARN shorter than a generated suffix", ref: "requested", entryName: "other", entryARN: "arn", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSecretsManagerClient{
				batchOutput: &awssecretsmanager.BatchGetSecretValueOutput{
					SecretValues: []smtypes.SecretValueEntry{{
						ARN:          aws.String(tt.entryARN),
						Name:         aws.String(tt.entryName),
						SecretString: aws.String("value"),
					}},
				},
			}

			values, err := NewResolver(fake, nil).Resolve(t.Context(), []string{tt.ref})

			if tt.wantError {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "does not match requested refs")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, map[string]string{tt.ref: "value"}, values)
		})
	}
}

// A failed batch item sends the resolver to per-ref requests; the warning it
// then emits has to say which item failed and why.
func TestSecretsManagerResolver_FallbackWarningDescribesBatchItemError(t *testing.T) {
	tests := []struct {
		name        string
		item        smtypes.APIErrorType
		wantWarning string
	}{
		{
			name:        "code and message",
			item:        smtypes.APIErrorType{ErrorCode: aws.String("AccessDeniedException"), SecretId: aws.String("a"), Message: aws.String("denied")},
			wantWarning: `batch get secret item failed for "a": AccessDeniedException (denied);`,
		},
		{
			name:        "code only",
			item:        smtypes.APIErrorType{ErrorCode: aws.String("AccessDeniedException"), SecretId: aws.String("a")},
			wantWarning: `batch get secret item failed for "a": AccessDeniedException;`,
		},
		{
			name:        "empty item",
			item:        smtypes.APIErrorType{},
			wantWarning: `batch get secret item failed for "<unknown>": UnknownError;`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeSecretsManagerClient{
				values:      map[string]string{"a": "va"},
				batchOutput: &awssecretsmanager.BatchGetSecretValueOutput{Errors: []smtypes.APIErrorType{tt.item}},
			}
			var warnings []string
			warn := func(_ context.Context, msg string) { warnings = append(warnings, msg) }

			got, err := NewResolver(fake, warn).Resolve(t.Context(), []string{"a"})

			require.NoError(t, err)
			assert.Equal(t, map[string]string{"a": "va"}, got)
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], tt.wantWarning)
		})
	}
}

func TestSecretsManagerResolver_BatchItemErrorFails(t *testing.T) {
	fake := &fakeSecretsManagerClient{
		batchItemCodes: map[string]string{"forbidden": "AccessDeniedException"},
		getErrors:      map[string]error{"forbidden": errors.New("access denied")},
	}
	l := NewResolver(fake, nil)

	_, err := l.Resolve(context.Background(), []string{"forbidden"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AccessDeniedException")
}

func TestSecretsManagerResolver_BinaryValueFails(t *testing.T) {
	fake := &fakeSecretsManagerClient{
		binaryValues: map[string][]byte{"binary": {0x01, 0x02}},
	}
	l := NewResolver(fake, nil)

	_, err := l.Resolve(context.Background(), []string{"binary"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only SecretString is supported")
}

func TestSecretsManagerResolver_FallbackFailureReturnsError(t *testing.T) {
	fake := &fakeSecretsManagerClient{
		batchErr:  errors.New("batch unavailable"),
		getErrors: map[string]error{"a": errors.New("boom")},
	}
	l := NewResolver(fake, nil)

	_, err := l.Resolve(context.Background(), []string{"a"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fallback GetSecretValue failed")
	assert.Contains(t, err.Error(), "batch error")
}

// The client the resolver builds must not repeat what a credential source
// answered: the SDK's errors quote it.
func TestSecretsManagerResolver_FromAWSConfigDropsCredentialErrorText(t *testing.T) {
	const marker = "CREDENTIAL-SOURCE-MARKER"
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{}, errors.New("response: " + marker)
		}),
	}

	_, err := NewResolverFromAWSConfig(cfg, nil).Resolve(context.Background(), []string{"s"})

	require.ErrorContains(t, err, "could not get AWS credentials")
	assert.NotContains(t, err.Error(), marker)
}
