package loader

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	cfgpkg "github.com/kahlstrm/secret-injector/pkg/config"
)

type envBinding struct {
	env      string
	optional bool
}

// Registry lazily builds resolvers for the providers it contains.
type Registry struct {
	onWarning WarningHandler
	// providers is written only by New, so it is read without locking.
	providers map[string]Provider

	mu        sync.Mutex // guards resolvers
	resolvers map[string]Resolver
}

// New creates a registry from the provided providers.
// Later providers replace earlier providers with the same Source.
func New(onWarning WarningHandler, providers ...Provider) *Registry {
	r := &Registry{
		onWarning: onWarning,
		providers: make(map[string]Provider, len(providers)),
		resolvers: make(map[string]Resolver, len(providers)),
	}
	for _, provider := range providers {
		if provider == nil {
			continue
		}
		r.providers[provider.Source()] = provider
	}
	return r
}

// No Close: every backend's client is HTTP, holding no connection pool or
// goroutines, so a discarded registry leaks nothing.

// ResolveAll loads all secrets from cfg using resolvers built from the registry's providers.
// Returns a map of env var name -> secret value.
func (r *Registry) ResolveAll(ctx context.Context, cfg cfgpkg.Config) (map[string]string, error) {
	bySource, err := r.groupBySource(cfg)
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(cfg.Secrets))
	var missingRequired []string

	for source, bindingsByRef := range bySource {
		resolver, err := r.resolverForSource(ctx, source)
		if err != nil {
			return nil, err
		}

		values, err := resolver.Resolve(ctx, slices.Collect(maps.Keys(bindingsByRef)))
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", source, err)
		}

		for ref, bindings := range bindingsByRef {
			if val, ok := values[ref]; ok {
				for _, binding := range bindings {
					out[binding.env] = val
				}
				continue
			}
			missingRequired = append(missingRequired, r.reportMissing(ctx, source, ref, bindings)...)
		}
	}

	if len(missingRequired) > 0 {
		sort.Strings(missingRequired)
		return nil, fmt.Errorf("missing required secrets: %s", strings.Join(missingRequired, ", "))
	}

	return out, nil
}

// groupBySource maps each source to its refs and the env vars bound to each
// ref, so a ref is requested once however many variables use it.
func (r *Registry) groupBySource(cfg cfgpkg.Config) (map[string]map[string][]envBinding, error) {
	bySource := make(map[string]map[string][]envBinding)
	for env, entry := range cfg.Secrets {
		if err := r.ValidateSource(entry.Source); err != nil {
			return nil, err
		}
		bindingsByRef, ok := bySource[entry.Source]
		if !ok {
			bindingsByRef = make(map[string][]envBinding)
			bySource[entry.Source] = bindingsByRef
		}
		bindingsByRef[entry.Ref] = append(bindingsByRef[entry.Ref], envBinding{env: env, optional: entry.Optional})
	}
	return bySource, nil
}

// reportMissing warns about each optional binding of a ref that was not found
// and returns a description of each required one.
func (r *Registry) reportMissing(ctx context.Context, source, ref string, bindings []envBinding) []string {
	var required []string
	for _, binding := range bindings {
		if !binding.optional {
			required = append(required, fmt.Sprintf("env %q (source %q, ref %q)", binding.env, source, ref))
			continue
		}
		if r.onWarning != nil {
			r.onWarning(ctx, fmt.Sprintf("optional secret not found for env %q (source %q, ref %q)", binding.env, source, ref))
		}
	}
	return required
}

// ValidateSource reports whether the registry can resolve the given source.
//
// Pass it to config.Load with config.WithSourceValidator so parsing rejects
// exactly the sources the registry cannot serve. The registry is the only list
// of backends; config knows what a source looks like, not which ones exist.
func (r *Registry) ValidateSource(source string) error {
	if r.hasSource(source) {
		return nil
	}
	available := r.Sources()
	if len(available) == 0 {
		return fmt.Errorf("%w: %s", ErrUnknownSource, source)
	}
	quoted := "'" + strings.Join(available, "', '") + "'"
	return fmt.Errorf("%w %q: supported sources are %s", ErrUnknownSource, source, quoted)
}

// Sources lists the sources the registry can resolve, sorted.
func (r *Registry) Sources() []string {
	// Never nil, so an empty registry still encodes as an empty JSON array.
	sources := make([]string, 0, len(r.providers))
	for source := range r.providers {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	return sources
}

// hasSource reports whether a provider is registered for source.
func (r *Registry) hasSource(source string) bool {
	_, ok := r.providers[source]
	return ok
}

// resolverForSource returns the resolver for a source the registry provides,
// building it on first use. A failed build is not cached, so a later call
// retries it.
func (r *Registry) resolverForSource(ctx context.Context, source string) (Resolver, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if resolver, ok := r.resolvers[source]; ok {
		return resolver, nil
	}

	resolver, err := r.providers[source].Build(ctx, r.onWarning)
	if err != nil {
		return nil, err
	}
	if isNilResolver(resolver) {
		return nil, fmt.Errorf("provider %q returned a nil resolver", source)
	}

	r.resolvers[source] = resolver
	return resolver, nil
}

func isNilResolver(resolver Resolver) bool {
	if resolver == nil {
		return true
	}
	v := reflect.ValueOf(resolver)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
