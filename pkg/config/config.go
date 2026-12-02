package config

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

var (
	sourcePattern  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Entry represents a single secret binding.
type Entry struct {
	Source   string `json:"source" yaml:"source"`
	Ref      string `json:"ref" yaml:"ref"`
	Optional bool   `json:"optional,omitempty" yaml:"optional,omitempty"`
}

// Secrets maps environment variable names to secret entries.
type Secrets map[string]Entry

// Config is the top-level configuration structure with a required `secrets` field.
type Config struct {
	Secrets Secrets `json:"secrets" yaml:"secrets"`
}

type loadOptions struct {
	vars               map[string]string
	sourceValidator    func(string) error
	hasSourceValidator bool
}

// LoadOption configures optional behavior for Load.
type LoadOption func(*loadOptions)

// WithVars enables {{.VAR}} substitution in refs using the provided values.
func WithVars(vars map[string]string) LoadOption {
	return func(o *loadOptions) {
		// Copied so later changes to the caller's map do not reach Load.
		o.vars = maps.Clone(vars)
	}
}

// WithSourceValidator overrides the source validation used by Load.
// Passing nil disables source membership validation.
func WithSourceValidator(validator func(string) error) LoadOption {
	return func(o *loadOptions) {
		o.sourceValidator = validator
		o.hasSourceValidator = true
	}
}

// Load reads and decodes a Config from the provided reader.
//
// {{.VAR}} placeholders in refs are resolved from WithVars when provided.
// Missing variables and malformed placeholders return errors.
func Load(r io.Reader, opts ...LoadOption) (Config, error) {
	options := loadOptions{vars: map[string]string{}}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if !options.hasSourceValidator {
		options.sourceValidator = defaultSourceValidator
	}

	var cfg Config
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return Config{}, errors.New("multiple YAML documents are not supported")
	} else if !errors.Is(err, io.EOF) {
		return Config{}, err
	}
	if cfg.Secrets == nil {
		return Config{}, errors.New("missing required field 'secrets'")
	}

	for env, entry := range cfg.Secrets {
		validated, err := validateEntry(env, entry, options)
		if err != nil {
			return Config{}, err
		}
		cfg.Secrets[env] = validated
	}

	return cfg, nil
}

// validateEntry checks one binding and returns it with its ref expanded.
func validateEntry(env string, entry Entry, options loadOptions) (Entry, error) {
	if !envNamePattern.MatchString(env) {
		return Entry{}, fmt.Errorf("invalid environment variable name %q: expected letters or underscore followed by letters, digits, or underscores", env)
	}
	if strings.TrimSpace(entry.Source) == "" {
		return Entry{}, fmt.Errorf("empty source for environment variable %q", env)
	}
	if !sourcePattern.MatchString(entry.Source) {
		return Entry{}, fmt.Errorf("invalid source %q for environment variable %q: expected lowercase letters, digits, and underscores", entry.Source, env)
	}

	if options.sourceValidator != nil {
		if err := options.sourceValidator(entry.Source); err != nil {
			return Entry{}, fmt.Errorf("environment variable %q: %w", env, err)
		}
	}

	ref, err := expandRef(entry.Ref, options.vars)
	if err != nil {
		return Entry{}, fmt.Errorf("ref for environment variable %q: %w", env, err)
	}
	if strings.TrimSpace(ref) == "" {
		return Entry{}, fmt.Errorf("empty ref for environment variable %q after template expansion", env)
	}
	entry.Ref = ref
	return entry, nil
}

// builtinSources is the fallback for callers using Load without a validator. The
// commands pass the registry's own sources instead, so this is not what the CLI
// enforces. Sources gated behind a build tag are listed only in builds that link
// their backend.
func builtinSources() []string {
	return slices.Concat([]string{"aws_ssm", "aws_secretsmanager"}, gcpSources)
}

func defaultSourceValidator(source string) error {
	sources := builtinSources()
	if slices.Contains(sources, source) {
		return nil
	}
	quoted := "'" + strings.Join(sources, "', '") + "'"
	return fmt.Errorf("unsupported source %q: supported sources are %s", source, quoted)
}

func expandRef(ref string, vars map[string]string) (string, error) {
	if !strings.Contains(ref, "{{") {
		return ref, nil
	}

	tmpl, err := template.New("ref").Option("missingkey=error").Parse(ref)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.Grow(len(ref))
	if err := tmpl.Execute(&b, vars); err != nil {
		return "", err
	}

	return b.String(), nil
}
