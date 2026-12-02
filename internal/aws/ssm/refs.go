package ssm

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// errUnmatchedParameter indicates a batch response held a parameter that could
// not be attributed to any ref in the request.
var errUnmatchedParameter = errors.New("GetParameters returned a parameter that matches no requested ref")

// errAmbiguousParameter indicates a batch response could not be attributed
// one-to-one: a parameter answers several requested refs, or several parameters
// answer one ref.
var errAmbiguousParameter = errors.New("GetParameters returned parameters that cannot be told apart")

// parameterRef is a requested ref split into what is needed to recognise its
// parameter in a batch response.
//
// A response does not echo the ref. It reports the parameter's bare name and
// ARN, and the version or label selector separately or, on some
// implementations, not at all. Refs to one parameter ("/a", "/a:3", its ARN)
// are therefore indistinguishable within a single response.
type parameterRef struct {
	// name is the ref without its ":version" or ":label" selector: a parameter
	// name, or an ARN for an ARN ref.
	name string
	// parameter is equal for refs that may address the same parameter.
	parameter string
}

// parseRef reads ref as the service does. The service ignores whitespace around
// a name, so " /a:2 " and "/a:1" address one parameter.
func parseRef(ref string) parameterRef {
	ref = strings.TrimSpace(ref)

	if arn, resource, ok := cutParameterARN(ref); ok {
		return parameterRef{
			name:      arn + resource,
			parameter: parameterKey(strings.TrimPrefix(resource, arnResourcePrefix)),
		}
	}

	name, _, _ := strings.Cut(ref, ":")
	return parameterRef{name: name, parameter: parameterKey(name)}
}

// arnResourcePrefix starts the resource part of a parameter ARN. The name
// follows it, with a single slash between them whether or not the name has one.
const arnResourcePrefix = "parameter/"

// cutParameterARN splits arn:partition:ssm:region:account:parameter/name[:selector]
// into the ARN up to its resource and the resource without the selector. Only
// that shape is an ARN: a parameter may itself be called "arn", and "arn:1" is
// then its first version.
func cutParameterARN(ref string) (arn, resource string, ok bool) {
	parts := strings.SplitN(ref, ":", 6)
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "ssm" || !strings.HasPrefix(parts[5], arnResourcePrefix) {
		return "", "", false
	}
	resource, _, _ = strings.Cut(parts[5], ":")
	return strings.Join(parts[:5], ":") + ":", resource, true
}

// parameterKey ignores the leading slash: "name" and "/name" share one ARN, so
// an ARN ref cannot tell which of the two it addresses. Treating them as the
// same parameter costs at most an extra request.
func parameterKey(name string) string {
	return strings.TrimLeft(name, "/")
}

// batchRefs splits refs into GetParameters batches in which every ref addresses
// a different parameter, so each returned parameter belongs to exactly one ref
// of its batch. Refs that share a parameter go to separate batches.
func batchRefs(refs []string) [][]string {
	var rounds [][]string
	seen := make(map[string]int, len(refs))
	for _, ref := range refs {
		parameter := parseRef(ref).parameter
		round := seen[parameter]
		seen[parameter]++
		if round == len(rounds) {
			rounds = append(rounds, nil)
		}
		rounds[round] = append(rounds[round], ref)
	}

	var batches [][]string
	for _, round := range rounds {
		batches = slices.AppendSeq(batches, slices.Chunk(round, ssmBatchMax))
	}
	return batches
}

// assignParameters stores each returned parameter's value under the requested
// ref it answers. The refs of a batch address different parameters, so a
// response that pairs them any other way than one-to-one was read differently
// by the service than it was here, and none of it is used.
func assignParameters(values map[string]string, requested []string, params []ssmtypes.Parameter) error {
	// A ref with nothing before its selector names no parameter and must not
	// match a response that omits a field.
	names := make(map[string]string, len(requested))
	for _, ref := range requested {
		if name := parseRef(ref).name; name != "" {
			names[ref] = name
		}
	}

	assigned := make(map[string]string, len(params))
	for _, p := range params {
		if p.Value == nil {
			continue
		}

		matches := 0
		for ref, name := range names {
			if name != aws.ToString(p.Name) && name != aws.ToString(p.ARN) {
				continue
			}
			if _, taken := assigned[ref]; taken {
				return errAmbiguousParameter
			}
			assigned[ref] = aws.ToString(p.Value)
			matches++
		}
		switch {
		case matches == 0:
			return errUnmatchedParameter
		case matches > 1:
			return errAmbiguousParameter
		}
	}

	maps.Copy(values, assigned)
	return nil
}
