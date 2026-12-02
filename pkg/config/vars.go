package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

// checkVars rejects substitution values that can only redirect a ref. Values
// are inserted into refs verbatim, so one that comes from a branch name or a
// request parameter chooses part of the secret's address. A ".." path segment
// walks out of the prefix the template wrote, and a control character has no
// place in any backend's names.
//
// It cannot make an untrusted value safe: on backends with hierarchical names a
// value containing "/" still selects a deeper path, which is also how trusted
// values are legitimately used.
func checkVars(vars map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		value := vars[name]
		if strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid value for variable %q: control characters are not allowed", name)
		}
		if slices.Contains(strings.Split(value, "/"), "..") {
			return fmt.Errorf("invalid value for variable %q: a \"..\" path segment is not allowed", name)
		}
	}
	return nil
}
