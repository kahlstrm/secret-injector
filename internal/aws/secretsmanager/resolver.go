package secretsmanager

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssecretsmanager "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/aws/smithy-go"

	awsconfig "github.com/kahlstrm/secret-injector/internal/aws/config"
)

type secretsManagerClient interface {
	BatchGetSecretValue(ctx context.Context, params *awssecretsmanager.BatchGetSecretValueInput, optFns ...func(*awssecretsmanager.Options)) (*awssecretsmanager.BatchGetSecretValueOutput, error)
	GetSecretValue(ctx context.Context, params *awssecretsmanager.GetSecretValueInput, optFns ...func(*awssecretsmanager.Options)) (*awssecretsmanager.GetSecretValueOutput, error)
}

// secretARNGeneratedSuffixLength includes the hyphen and six characters appended by Secrets Manager.
const secretARNGeneratedSuffixLength = 7

var errBatchItemFailure = errors.New("batch get secret item failed")

// Resolver resolves secrets from AWS Secrets Manager.
type Resolver struct {
	client    secretsManagerClient
	onWarning func(context.Context, string)
}

const secretsManagerBatchMax = 20

// NewResolver creates a secrets manager resolver with an injected client. The
// client's errors are returned and printed as they are; only the client
// NewResolverFromAWSConfig builds keeps what a credential source answered out
// of them.
func NewResolver(client secretsManagerClient, onWarning func(context.Context, string)) *Resolver {
	return &Resolver{client: client, onWarning: onWarning}
}

// NewResolverFromAWSConfig constructs a secrets manager resolver from shared
// AWS SDK config. Its client's errors from getting credentials are safe to
// print.
func NewResolverFromAWSConfig(cfg aws.Config, onWarning func(context.Context, string)) *Resolver {
	client := awssecretsmanager.NewFromConfig(cfg, func(options *awssecretsmanager.Options) {
		options.APIOptions = append(options.APIOptions, awsconfig.RedactCredentialErrors)
	})
	return &Resolver{client: client, onWarning: onWarning}
}

// Resolve resolves the requested secret refs. It prefers BatchGetSecretValue
// and falls back to one GetSecretValue per ref when the batch API cannot serve
// them. Refs that do not exist are omitted from the result.
func (r *Resolver) Resolve(ctx context.Context, refs []string) (map[string]string, error) {
	unique := slices.Compact(slices.Sorted(slices.Values(refs)))

	values, batchErr, err := r.resolveBatched(ctx, unique)
	if err != nil {
		return nil, err
	}
	if batchErr == nil {
		return values, nil
	}
	return r.resolveEach(ctx, unique, batchErr)
}

// resolveBatched fetches refs in BatchGetSecretValue chunks and reports two
// kinds of failure. batchErr means the batch API could not serve the refs (the
// request failed, or an item failed for a reason other than not existing), so
// the caller may retry ref by ref. err means a response was unusable (a value
// for a ref that was not requested, or a binary secret), which a retry would
// not change.
func (r *Resolver) resolveBatched(ctx context.Context, refs []string) (values map[string]string, batchErr, err error) {
	values = make(map[string]string, len(refs))
	for chunk := range slices.Chunk(refs, secretsManagerBatchMax) {
		out, requestErr := r.client.BatchGetSecretValue(ctx, &awssecretsmanager.BatchGetSecretValueInput{SecretIdList: chunk})
		if requestErr != nil {
			return nil, requestErr, nil
		}

		chunkValues, collectErr := collectBatchValues(chunk, out)
		if errors.Is(collectErr, errBatchItemFailure) {
			return nil, collectErr, nil
		}
		if collectErr != nil {
			return nil, nil, collectErr
		}
		maps.Copy(values, chunkValues)
	}
	return values, nil, nil
}

// resolveEach fetches refs one GetSecretValue at a time after the batch API
// failed with batchErr. It tries every ref, returns the first failure, and
// warns about the fallback only when there was none.
func (r *Resolver) resolveEach(ctx context.Context, refs []string, batchErr error) (map[string]string, error) {
	values := make(map[string]string, len(refs))
	var firstErr error
	for _, ref := range refs {
		value, found, err := r.getSecretValue(ctx, ref)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("fallback GetSecretValue failed for %q: %w (batch error: %v)", ref, err, batchErr)
			}
			continue
		}
		if found {
			values[ref] = value
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}

	if r.onWarning != nil {
		r.onWarning(ctx, fmt.Sprintf("BatchGetSecretValue failed: %v; fell back to per-name requests", batchErr))
	}
	return values, nil
}

// getSecretValue reads one secret. found is false when the secret does not exist.
func (r *Resolver) getSecretValue(ctx context.Context, ref string) (value string, found bool, err error) {
	out, err := r.client.GetSecretValue(ctx, &awssecretsmanager.GetSecretValueInput{SecretId: &ref})
	if isNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}

	value, err = extractSecretString(ref, out.SecretString, out.SecretBinary)
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

func collectBatchValues(requested []string, out *awssecretsmanager.BatchGetSecretValueOutput) (map[string]string, error) {
	values := make(map[string]string, len(requested))
	requestedSet := make(map[string]struct{}, len(requested))
	for _, ref := range requested {
		requestedSet[ref] = struct{}{}
	}

	for _, entry := range out.SecretValues {
		ref := matchRequestedRef(requestedSet, aws.ToString(entry.Name), aws.ToString(entry.ARN))
		if ref == "" {
			return nil, errors.New("batch get secret returned a value that does not match requested refs")
		}

		value, err := extractSecretString(ref, entry.SecretString, entry.SecretBinary)
		if err != nil {
			return nil, err
		}
		values[ref] = value
	}

	for _, entryErr := range out.Errors {
		code := aws.ToString(entryErr.ErrorCode)
		if isNotFoundCode(code) {
			continue
		}

		secretID := cmp.Or(aws.ToString(entryErr.SecretId), "<unknown>")
		code = cmp.Or(code, "UnknownError")
		if msg := aws.ToString(entryErr.Message); msg != "" {
			return nil, fmt.Errorf("%w for %q: %s (%s)", errBatchItemFailure, secretID, code, msg)
		}
		return nil, fmt.Errorf("%w for %q: %s", errBatchItemFailure, secretID, code)
	}

	return values, nil
}

func matchRequestedRef(requested map[string]struct{}, name, arn string) string {
	if _, ok := requested[name]; ok {
		return name
	}
	if _, ok := requested[arn]; ok {
		return arn
	}

	if len(arn) < secretARNGeneratedSuffixLength {
		return ""
	}
	ref := arn[:len(arn)-secretARNGeneratedSuffixLength]
	if arn[len(ref)] != '-' {
		return ""
	}
	if _, ok := requested[ref]; ok {
		return ref
	}

	return ""
}

func extractSecretString(secretID string, secretString *string, secretBinary []byte) (string, error) {
	if secretString != nil {
		return aws.ToString(secretString), nil
	}
	if len(secretBinary) > 0 {
		return "", fmt.Errorf("secret %q returned binary data; only SecretString is supported", secretID)
	}
	return "", fmt.Errorf("secret %q returned no secret value", secretID)
}

func isNotFound(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return isNotFoundCode(apiErr.ErrorCode())
}

func isNotFoundCode(code string) bool {
	return code == (&smtypes.ResourceNotFoundException{}).ErrorCode()
}
