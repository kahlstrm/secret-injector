package config

import (
	"context"
	"errors"
	"fmt"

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
