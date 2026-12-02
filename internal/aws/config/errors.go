package config

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"

	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// identityStep is the ID of the SDK's request step that gets the credentials a
// request is signed with.
const identityStep = "GetIdentity"

// RedactCredentialErrors is an API option for a service client. It replaces
// the text of every error from getting the credentials for a request.
//
// The sources that hand out credentials answer with the credentials, and the
// SDK's errors quote those answers: the whole output of a credential_process
// helper it cannot use, the message of an instance metadata response that is
// not a success, fields of a response it cannot decode, and the URL of a
// request it cannot send. The SDK returns those errors as plain text without a
// type, so they cannot be told apart from harmless ones, and none of it is
// printed: the message names the request that failed, when it is one the SDK
// makes, and its HTTP status. The SDK's error stays reachable through Unwrap.
//
// Errors from the request itself, once it has credentials, are left alone.
func RedactCredentialErrors(stack *middleware.Stack) error {
	resolve, ok := stack.Finalize.Get(identityStep)
	if !ok {
		return fmt.Errorf("the AWS SDK request has no %s step", identityStep)
	}
	_, err := stack.Finalize.Swap(identityStep, &credentialErrorRedactor{resolve: resolve})
	return err
}

// credentialErrorRedactor runs the SDK's identity step in its place.
type credentialErrorRedactor struct {
	resolve middleware.FinalizeMiddleware
}

func (m *credentialErrorRedactor) ID() string { return m.resolve.ID() }

func (m *credentialErrorRedactor) HandleFinalize(
	ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler,
) (middleware.FinalizeOutput, middleware.Metadata, error) {
	// The step calls the rest of the request once it has credentials. An error
	// from before that is an error from getting them.
	gotCredentials := false
	rest := middleware.FinalizeHandlerFunc(func(ctx context.Context, in middleware.FinalizeInput) (middleware.FinalizeOutput, middleware.Metadata, error) {
		gotCredentials = true
		return next.HandleFinalize(ctx, in)
	})
	out, metadata, err := m.resolve.HandleFinalize(ctx, in, rest)
	if err != nil && !gotCredentials {
		err = &credentialsError{err: err}
	}
	return out, metadata, err
}

type credentialsError struct {
	err error
}

func (e *credentialsError) Unwrap() error { return e.err }

func (e *credentialsError) Error() string {
	return "could not get AWS credentials: " + describeCredentialFailure(e.err)
}

// credentialRequests are the requests the SDK's credential sources make, by
// service and operation as the SDK names them. Only these names are printed: a
// credentials provider that is not the SDK's can put any text in an error's
// service and operation.
var credentialRequests = map[[2]string]bool{
	{"ec2imds", "getToken"}:              true,
	{"ec2imds", "GetMetadata"}:           true,
	{"STS", "AssumeRole"}:                true,
	{"STS", "AssumeRoleWithWebIdentity"}: true,
	{"SSO", "GetRoleCredentials"}:        true,
	{"SSO OIDC", "CreateToken"}:          true,
}

// describeCredentialFailure says what failed using only the types of the
// SDK's errors, the names in credentialRequests, and HTTP status codes.
func describeCredentialFailure(err error) string {
	var processErr *processcreds.ProviderError
	if errors.As(err, &processErr) {
		return "the credential_process command failed or did not print usable credentials"
	}
	var endpointErr *containerCredentialsError
	if errors.As(err, &endpointErr) {
		return endpointErr.Error()
	}

	// A source can call another, as a role assumed with instance credentials
	// does. The innermost request is the one that failed first.
	what := "the configured credential source"
	var request *smithy.OperationError
	for errors.As(err, &request) {
		what = "the configured credential source"
		if name := [2]string{request.Service(), request.Operation()}; credentialRequests[name] {
			what = fmt.Sprintf("the %s %s request", name[0], name[1])
		}
		err = request.Err
	}

	var status interface{ HTTPStatusCode() int }
	var sendErr *smithyhttp.RequestSendError
	switch {
	case errors.As(err, &status) && status.HTTPStatusCode() != 0:
		return fmt.Sprintf("%s was answered with HTTP status %d", what, status.HTTPStatusCode())
	case errors.Is(err, context.DeadlineExceeded):
		return what + " timed out"
	case errors.As(err, &sendErr):
		return what + " could not be sent"
	default:
		return what + " failed"
	}
}

// containerCredentialsEndpoint names the endpoint by the settings that select it.
const containerCredentialsEndpoint = "the AWS container credentials endpoint (AWS_CONTAINER_CREDENTIALS_FULL_URI or AWS_CONTAINER_CREDENTIALS_RELATIVE_URI)"

// withSafeContainerCredentialErrors replaces the text of every error the
// container credentials endpoint client returns. The SDK's errors for it quote
// what the endpoint answered: the whole body of a plain-text error response,
// fields of a response it cannot decode, and, when the request cannot be sent,
// the configured URL with its path and query. The endpoint is where the
// credentials come from and its URL can carry a token, so none of that may be
// printed.
//
// The replacement happens outside the client's retries, and the SDK's error
// stays reachable through Unwrap.
func withSafeContainerCredentialErrors() func(*awscfg.LoadOptions) error {
	redact := middleware.InitializeMiddlewareFunc("RedactContainerCredentialErrors", func(
		ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler,
	) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, metadata, err := next.HandleInitialize(ctx, in)
		if err != nil {
			err = &containerCredentialsError{err: err}
		}
		return out, metadata, err
	})
	return awscfg.WithEndpointCredentialOptions(func(options *endpointcreds.Options) {
		options.APIOptions = append(slices.Clone(options.APIOptions), func(stack *middleware.Stack) error {
			return stack.Initialize.Add(redact, middleware.Before)
		})
	})
}

type containerCredentialsError struct {
	err error
}

func (e *containerCredentialsError) Unwrap() error { return e.err }

func (e *containerCredentialsError) Error() string {
	var status interface{ HTTPStatusCode() int }
	if errors.As(e.err, &status) && status.HTTPStatusCode() != 0 {
		return fmt.Sprintf("%s answered with HTTP status %d", containerCredentialsEndpoint, status.HTTPStatusCode())
	}
	var sendErr *smithyhttp.RequestSendError
	if errors.As(e.err, &sendErr) {
		return "could not reach " + containerCredentialsEndpoint
	}
	return containerCredentialsEndpoint + " did not return usable credentials"
}

// redactLoadError returns an error from loading AWS configuration in a form
// that is safe to print. A URL the SDK cannot parse is quoted whole in its
// error, path and query included, and the one URL it parses while loading is
// the container credentials endpoint. That text is replaced; err stays
// reachable through Unwrap.
//
// Any other error is returned unchanged. The SDK's other load errors quote the
// invalid value of a setting, such as a retry mode. Those settings do not hold
// secrets, and the value is what the reader needs to correct it.
func redactLoadError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	return &invalidURLError{err: err}
}

type invalidURLError struct {
	err error
}

func (e *invalidURLError) Unwrap() error { return e.err }

func (e *invalidURLError) Error() string {
	return "an AWS setting holds a URL that is not valid; check AWS_CONTAINER_CREDENTIALS_FULL_URI"
}
