//go:build integration

package resolvercontract

import (
	"context"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ResolveFunc resolves refs for one contract path.
type ResolveFunc func(context.Context, []string) (map[string]string, error)

// Fixture provides seeded refs and resolvers for shared integration behavior.
type Fixture struct {
	Resolve         ResolveFunc
	FallbackResolve ResolveFunc
	Values          map[string]string
	MissingRef      string
}

type resolverPath struct {
	name    string
	resolve ResolveFunc
}

// Run verifies common found and missing semantics against each provided resolver,
// and that resolving leaks no goroutines.
func Run(t *testing.T, fixture Fixture) {
	t.Helper()
	assertNoGoroutineLeaks(t)
	require.NotNil(t, fixture.Resolve)
	require.NotEmpty(t, fixture.Values)
	require.NotEmpty(t, fixture.MissingRef)
	_, exists := fixture.Values[fixture.MissingRef]
	require.False(t, exists, "missing ref must not be seeded")

	paths := []resolverPath{
		{name: "default", resolve: fixture.Resolve},
	}
	if fixture.FallbackResolve != nil {
		paths = append(paths, resolverPath{name: "fallback", resolve: fixture.FallbackResolve})
	}

	refs := make([]string, 0, len(fixture.Values))
	for ref := range fixture.Values {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			t.Run("returns one found ref", func(t *testing.T) {
				ref := refs[0]
				actual, err := path.resolve(t.Context(), []string{ref})

				require.NoError(t, err)
				assert.Equal(t, map[string]string{ref: fixture.Values[ref]}, actual)
			})

			t.Run("returns found refs", func(t *testing.T) {
				actual, err := path.resolve(t.Context(), refs)

				require.NoError(t, err)
				assert.Equal(t, fixture.Values, actual)
			})

			t.Run("leaves the caller's refs untouched", func(t *testing.T) {
				// Unsorted and with a duplicate, so sorting or compacting in
				// place would show.
				requested := append(slices.Clone(refs), refs[0])
				slices.Reverse(requested)
				want := slices.Clone(requested)

				actual, err := path.resolve(t.Context(), requested)

				require.NoError(t, err)
				assert.Equal(t, fixture.Values, actual)
				assert.Equal(t, want, requested)
			})

			t.Run("omits missing ref", func(t *testing.T) {
				values, err := path.resolve(t.Context(), []string{fixture.MissingRef})

				require.NoError(t, err)
				assert.Empty(t, values)
			})

			t.Run("returns found and omits missing ref", func(t *testing.T) {
				requested := append(append([]string(nil), refs...), fixture.MissingRef)
				actual, err := path.resolve(t.Context(), requested)

				require.NoError(t, err)
				assert.Equal(t, fixture.Values, actual)
			})
		})
	}
}
