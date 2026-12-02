package main

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os/exec"
	"slices"
	"strings"

	"github.com/kahlstrm/secret-injector/pkg/config"
)

// checkEnvFormat rejects values the env format cannot carry. It prints one
// unquoted NAME=VALUE per line, so a value with a line break would be read back
// as further assignments: a truncated secret plus whatever names its remaining
// lines happen to spell. The error lists names only, never values.
func checkEnvFormat(values map[string]string) error {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if strings.ContainsAny(values[name], "\n\r") {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("cannot print %s in env format: the value contains a line break; use --format=export or --format=json", strings.Join(names, ", "))
}

// checkEnvValues rejects values no environment can hold. A NUL byte ends a C
// string, so the kernel refuses the whole environment with a bare "invalid
// argument" that names no variable. The error lists names only, never values.
func checkEnvValues(values map[string]string) error {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if strings.ContainsRune(values[name], 0) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("cannot use %s as an environment value: the value contains a NUL byte", strings.Join(names, ", "))
}

// checkUnsetNames rejects --unset arguments that cannot name a variable. The
// error does not repeat the argument: a caller who writes NAME=VALUE by mistake
// has put a value there that may be the secret they meant to remove.
func checkUnsetNames(names []string) error {
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return errors.New("invalid --unset value: expected a variable name without \"=\"")
		}
	}
	return nil
}

// withoutEnv returns the NAME=VALUE entries of current whose name is not listed.
func withoutEnv(current []string, names []string) []string {
	if len(names) == 0 {
		return current
	}
	drop := make(map[string]struct{}, len(names))
	for _, name := range names {
		drop[name] = struct{}{}
	}
	kept := make([]string, 0, len(current))
	for _, entry := range current {
		name, _, _ := strings.Cut(entry, "=")
		if _, ok := drop[name]; !ok {
			kept = append(kept, entry)
		}
	}
	return kept
}

// inheritedOptional lists, sorted, the optional secrets that were not resolved
// while the inherited environment holds a non-empty value under their name. The
// command sees that inherited value, which is not what the binding was meant to
// deliver. Entries dropped by --keep-existing are not in configured.
func inheritedOptional(configured config.Secrets, resolved map[string]string, inherited []string) []string {
	set := make(map[string]struct{}, len(inherited))
	for _, entry := range inherited {
		if name, value, _ := strings.Cut(entry, "="); value != "" {
			set[name] = struct{}{}
		}
	}

	var names []string
	for name, entry := range configured {
		if !entry.Optional {
			continue
		}
		if _, ok := resolved[name]; ok {
			continue
		}
		if _, ok := set[name]; ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// commandLookupError explains why the command cannot be started, keeping the
// reason the lookup failed: a path that exists but may not be executed is not
// "not found". A bare name is searched for on PATH, where a file that is not
// executable is skipped like any other non-match, so it is reported as not found.
func commandLookupError(command string, err error) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("command not found: %s", command)
	}
	var lookupErr *exec.Error
	if errors.As(err, &lookupErr) {
		err = lookupErr.Err
	}
	return fmt.Errorf("cannot execute %s: %w", command, err)
}
