//go:build !gcp

package loader

import "errors"

// ErrGCPProjectRequired indicates a bare secret ref was used without a project.
// Builds without the gcp tag link no Google Secret Manager provider, so nothing
// returns it here; it is declared so code that checks for it compiles under
// either tag set.
var ErrGCPProjectRequired = errors.New("gcp project required to resolve short secret refs")

// gcpProviders returns nothing, so the linker drops the Google SDK and its gRPC
// and protobuf dependencies from this build.
func gcpProviders(GCPOptions) []Provider { return nil }
