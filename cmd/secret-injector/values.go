package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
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
