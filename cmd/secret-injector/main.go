package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/config"
	"github.com/kahlstrm/secret-injector/pkg/loader"
)

const defaultConfigFile = "secret-injector.yaml"

// execCommandArgs is how many positional arguments exec reads before it stops
// looking for its own flags: the command name.
var execCommandArgs = 1

// configFlags returns the flags every command uses to locate its config and
// fill ref templates. Each call returns new flags, so commands share no state.
func configFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringSliceFlag{
			Name:  "var",
			Usage: "ref substitution variable in NAME=VALUE form (repeatable)",
		},
		&cli.StringFlag{
			Name:      "config-file",
			Aliases:   []string{"f"},
			Usage:     "path to config file (default: " + defaultConfigFile + "; use '-' for stdin)",
			TakesFile: true,
		},
		&cli.StringFlag{
			Name:  "config",
			Usage: "inline config string (YAML or JSON)",
		},
	}
}

// warnTo returns a handler that prints resolution warnings to w.
func warnTo(w io.Writer) loader.WarningHandler {
	return func(_ context.Context, msg string) {
		fmt.Fprintln(w, "warning:", msg)
	}
}

func main() {
	cmd := newRootCmd(validateCmd(), fetchCmd(), execCmd())

	if err := cmd.Run(context.Background(), os.Args); err != nil {
		// Let cli handle formatting of errors; keep this simple
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func init() {
	// The CLI library answers its own help flag before a command's action runs
	// and reports success, even when parsing failed after the flag: it drops
	// the error and every argument it had not reached. `exec --help --unknown
	// COMMAND` then exits 0 without running the command. Without the library's
	// flag a parse error is an error, and the commands answer --help
	// themselves, in answeringHelp and rootAction.
	cli.HelpFlag = nil
}

// newRootCmd builds the root command over its subcommands, so tests can run a
// substituted subcommand under the real root. It gives every command its help
// flag.
func newRootCmd(commands ...*cli.Command) *cli.Command {
	for _, command := range commands {
		answerHelp(command)
	}
	return &cli.Command{
		Name:                  "secret-injector",
		Usage:                 "Load secrets from cloud providers into environment variables.",
		Version:               buildVersion(),
		EnableShellCompletion: true,
		// The library's help command would take the place of a command that
		// exec is asked to run under the name "help". rootAction answers
		// `help` instead.
		HideHelpCommand: true,
		// A flag named version keeps the library from adding its own, which it
		// answers before looking at what follows.
		Flags: []cli.Flag{
			helpFlag(),
			&cli.BoolFlag{Name: "version", Aliases: []string{"v"}, Usage: "print the version", HideDefault: true, Local: true},
		},
		Commands: commands,
		Action:   rootAction,
		// The commands the library generates for `completion` need the help
		// flag as well.
		ConfigureShellCompletionCommand: answerHelp,
	}
}

// answerHelp gives command and its subcommands the help flag and the handling
// of it in answeringHelp.
func answerHelp(command *cli.Command) {
	command.Flags = append(command.Flags, helpFlag())
	command.Action = answeringHelp(command.Action)
	for _, sub := range command.Commands {
		answerHelp(sub)
	}
}

func helpFlag() cli.Flag {
	return &cli.BoolFlag{Name: "help", Aliases: []string{"h"}, Usage: "show help", HideDefault: true, Local: true}
}

// errHelpWithArguments is returned when help or the version is asked for on a
// command line that also asks for something else.
var errHelpWithArguments = errors.New(`help and version are only printed when nothing else is asked for; remove the other arguments, or write "--" before a command if the option belongs to it`)

// isHelpWord reports whether arg asks for help the way a command name does.
func isHelpWord(arg string) bool {
	return arg == "help" || arg == "h"
}

// rootAction runs when no subcommand was named: it prints the version or help,
// and answers `help` and `help COMMAND`.
func rootAction(ctx context.Context, c *cli.Command) error {
	args := c.Args().Slice()
	version, help := c.Bool("version"), c.Bool("help")
	switch {
	case version && (help || len(args) > 0):
		return errHelpWithArguments
	case version:
		cli.ShowVersion(c)
		return nil
	case len(args) == 0, len(args) == 1 && isHelpWord(args[0]):
		return cli.ShowRootCommandHelp(c)
	case len(args) == 2 && isHelpWord(args[0]) && isHelpWord(args[1]):
		_, err := fmt.Fprintf(c.Root().Writer, "USAGE:\n   %[1]s help [COMMAND]\n\nShows help for %[1]s or for one of its commands.\n", c.Name)
		return err
	case len(args) == 2 && isHelpWord(args[0]) && c.Command(args[1]) != nil:
		return cli.ShowCommandHelp(ctx, c, args[1])
	case help || isHelpWord(args[0]):
		return errHelpWithArguments
	default:
		return fmt.Errorf("unknown command %q; run `%s help` for the commands", args[0], c.Name)
	}
}

// answeringHelp wraps a subcommand's action so that --help, on the subcommand
// or ahead of it, prints the subcommand's help instead of running it. Help is
// only printed when the command line asks for nothing else: a caller that sees
// exit status 0 from `exec COMMAND` takes it to mean the command ran.
//
// A subcommand that documents no arguments takes none. It answers `help` and
// `h` in their place, as the library's help command did, and refuses anything
// else before it reads a configuration or contacts a backend. For exec those
// words name the command to run.
//
// A subcommand without an action only has subcommands. It prints its help, and
// answers `help SUBCOMMAND` the way the root command does.
func answeringHelp(action cli.ActionFunc) cli.ActionFunc {
	return func(ctx context.Context, c *cli.Command) error {
		root := c.Root()
		args := c.Args().Slice()
		takesArguments := c.ArgsUsage != ""
		helpWord := !takesArguments && len(args) == 1 && isHelpWord(args[0])
		// The flag counts wherever it stands: on this command, on the root, or
		// on a command between them, as in `completion --help bash`.
		help := slices.ContainsFunc(c.Lineage(), func(command *cli.Command) bool { return command.Bool("help") })
		switch {
		case root.Bool("version"):
			return errHelpWithArguments
		case action == nil && !help && len(args) == 2 && isHelpWord(args[0]) && c.Command(args[1]) != nil:
			return cli.ShowCommandHelp(ctx, c, args[1])
		case help && len(args) > 0 && !helpWord:
			return errHelpWithArguments
		case !takesArguments && len(args) > 0 && !helpWord:
			return fmt.Errorf("%s got an argument it does not take", c.Name)
		case help || helpWord || action == nil:
			// Lineage starts with the command itself; its parent follows.
			return cli.ShowCommandHelp(ctx, c.Lineage()[1], c.Name)
		default:
			return action(ctx, c)
		}
	}
}

// fetchCmd returns the `fetch` subcommand, which resolves secrets and prints
// them in the chosen format: env (default), json, or export.
func fetchCmd() *cli.Command {
	return newFetchCmd(newDefaultRegistry)
}

// newFetchCmd builds `fetch` around the registry it resolves from, so tests can
// substitute it.
func newFetchCmd(newRegistry func(*cli.Command) *loader.Registry) *cli.Command {
	formatFlag := &cli.StringFlag{
		Name:  "format",
		Usage: "output format: env, json, export",
		Value: "env",
	}
	return &cli.Command{
		Name:  "fetch",
		Usage: "Resolve and print environment variable bindings",
		Flags: slices.Concat([]cli.Flag{formatFlag, timeoutFlag()}, configFlags(), backendFlags()),
		Action: func(ctx context.Context, c *cli.Command) error {
			// Reject an unknown format before contacting any backend.
			write, err := valueWriter(c.String("format"))
			if err != nil {
				return err
			}

			registry := newRegistry(c)
			cfg, err := loadConfigFromInput(c, config.WithSourceValidator(registry.ValidateSource))
			if err != nil {
				return err
			}

			values, err := resolveAll(ctx, c, registry, cfg)
			if err != nil {
				return err
			}
			if err := checkEnvValues(values); err != nil {
				return err
			}
			return write(c.Root().Writer, values)
		},
	}
}

// valueWriter returns the function that prints resolved values in format.
func valueWriter(format string) (func(io.Writer, map[string]string) error, error) {
	switch format {
	case "env":
		return writeEnv, nil
	case "json":
		return func(w io.Writer, values map[string]string) error {
			return writeIndentedJSON(w, values)
		}, nil
	case "export":
		return writeExport, nil
	default:
		return nil, fmt.Errorf("unknown format %q: must be env, json, or export", format)
	}
}

// writeEnv prints raw KEY=VALUE lines, sorted by key. It prints nothing when a
// value cannot be carried on one line.
func writeEnv(w io.Writer, values map[string]string) error {
	if err := checkEnvFormat(values); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if _, err := fmt.Fprintf(w, "%s=%s\n", k, values[k]); err != nil {
			return err
		}
	}
	return nil
}

// writeExport prints POSIX shell export statements, sorted by key.
func writeExport(w io.Writer, values map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(values)) {
		if _, err := fmt.Fprintf(w, "export %s=%s\n", k, shellQuote(values[k])); err != nil {
			return err
		}
	}
	return nil
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// execCmd returns the `exec` subcommand that loads secrets and executes a command.
func execCmd() *cli.Command {
	return newExecCmd(newDefaultRegistry, syscall.Exec)
}

// newExecCmd builds `exec` around the registry it resolves from and the call that
// replaces the process, so tests can substitute both.
func newExecCmd(
	newRegistry func(*cli.Command) *loader.Registry,
	execProcess func(binary string, args []string, env []string) error,
) *cli.Command {
	keepExistingFlag := &cli.BoolFlag{
		Name:  "keep-existing",
		Usage: "keep variables already set to a non-empty value instead of resolving them",
	}
	unsetFlag := &cli.StringSliceFlag{
		Name:  "unset",
		Usage: "remove an inherited variable from the command's environment (repeatable)",
	}
	return &cli.Command{
		Name:      "exec",
		Usage:     "Load secrets and execute a command with them as environment variables",
		ArgsUsage: "-- COMMAND [ARGS...]",
		// Everything from the command on belongs to the command. Without this the
		// CLI library keeps reading flags after it, so the command's own arguments
		// could replace the injector's configuration.
		StopOnNthArg: &execCommandArgs,
		Flags:        slices.Concat([]cli.Flag{keepExistingFlag, unsetFlag, timeoutFlag()}, configFlags(), backendFlags()),
		Action: func(ctx context.Context, c *cli.Command) error {
			args, err := commandArgs(c)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return errors.New("no command specified; usage: exec [flags] -- COMMAND [ARGS...]")
			}

			unset := c.StringSlice("unset")
			if err := checkUnsetNames(unset); err != nil {
				return err
			}

			registry := newRegistry(c)
			cfg, err := loadConfigFromInput(c, config.WithSourceValidator(registry.ValidateSource))
			if err != nil {
				return err
			}
			if c.Bool("keep-existing") {
				// A variable that is being removed is not an existing value to keep.
				kept := withoutSetEnv(cfg.Secrets)
				for _, name := range unset {
					if entry, ok := cfg.Secrets[name]; ok {
						kept[name] = entry
					}
				}
				cfg.Secrets = kept
			}

			var secrets map[string]string
			if len(cfg.Secrets) > 0 {
				secrets, err = resolveAll(ctx, c, registry, cfg)
				if err != nil {
					return err
				}
			}

			if err := checkEnvValues(secrets); err != nil {
				return err
			}

			inherited := withoutEnv(os.Environ(), unset)
			warn := warnTo(c.Root().ErrWriter)
			for _, name := range inheritedOptional(cfg.Secrets, secrets, inherited) {
				warn(ctx, fmt.Sprintf("optional secret for %s was not found; the command keeps the inherited value of %s (pass --unset %s to remove it)", name, name, name))
			}
			env := mergeEnv(inherited, secrets)

			binary, err := exec.LookPath(args[0])
			if err != nil {
				return commandLookupError(args[0], err)
			}

			if err := execProcess(binary, args, env); err != nil {
				return fmt.Errorf("execute %s: %w", binary, err)
			}
			return nil
		},
	}
}

// errCommandArgsNotVerbatim is returned when the CLI library did not hand over
// the command and its arguments exactly as they were written.
var errCommandArgsNotVerbatim = errors.New(`cannot tell exec's options from the command's arguments; write "--" before the command`)

// commandArgs returns the command and its arguments, which must be the end of
// the command line exactly as written.
//
// StopOnNthArg stops the CLI library reading flags at the command name, with
// two exceptions: when the next argument is "--" the library drops it, and when
// it is blank the library keeps reading what follows as exec's own flags. In
// both cases an argument goes missing, so what the library parsed is no longer
// the end of the command line. Checking that, instead of looking for the two
// cases, also refuses any other way an argument could get lost or changed.
func commandArgs(c *cli.Command) ([]string, error) {
	args := c.Args().Slice()
	// What exec was given: its own name, its flags, then the command.
	given := c.Root().Args().Slice()
	if len(args) > len(given) || !slices.Equal(args, given[len(given)-len(args):]) {
		return nil, errCommandArgsNotVerbatim
	}
	return args, nil
}

// withoutSetEnv drops the entries whose environment variable already has a
// non-empty value, so they are never sent to a backend. An empty value counts as
// unset: Docker Compose passes `${OVERRIDE_FOO:-}` through as an empty variable,
// which must still fall back to the backend.
func withoutSetEnv(secrets config.Secrets) config.Secrets {
	unset := make(config.Secrets, len(secrets))
	for name, entry := range secrets {
		if os.Getenv(name) == "" {
			unset[name] = entry
		}
	}
	return unset
}

// validateCmd returns the `validate` subcommand.
func validateCmd() *cli.Command {
	// --debug is the flag's original name, kept as an alias.
	printFlag := &cli.BoolFlag{
		Name:    "print",
		Aliases: []string{"debug"},
		Usage:   "print the parsed config as JSON, with rendered refs",
	}
	return &cli.Command{
		Name:  "validate",
		Usage: "Parse and validate the configuration (no secret fetching)",
		Flags: slices.Concat([]cli.Flag{printFlag}, configFlags()),
		Action: func(ctx context.Context, c *cli.Command) error {
			// Validation resolves nothing, so the registry has no warnings to report.
			cfg, err := loadConfigFromInput(c, config.WithSourceValidator(loader.Default(nil).ValidateSource))
			if err != nil {
				return err
			}
			if c.Bool("print") {
				return writeIndentedJSON(c.Root().Writer, cfg)
			}
			return nil
		},
	}
}

// newDefaultRegistry builds the registry of built-in backends that a command's
// backend flags configure.
func newDefaultRegistry(c *cli.Command) *loader.Registry {
	return loader.DefaultWithOptions(warnTo(c.Root().ErrWriter), backendOptions(c))
}

// loadConfigFromInput reads either --config or --config-file,
// validates --var assignments, and decodes it via pkg/config with ref substitution.
func loadConfigFromInput(c *cli.Command, opts ...config.LoadOption) (config.Config, error) {
	inline := strings.TrimSpace(c.String("config"))
	path := strings.TrimSpace(c.String("config-file"))
	vars, err := parseVars(c.StringSlice("var"))
	if err != nil {
		return config.Config{}, err
	}

	if inline != "" && path != "" {
		return config.Config{}, errors.New("only one of --config or --config-file may be provided")
	}

	var r io.Reader
	switch {
	case inline != "":
		r = strings.NewReader(inline)
	case path == "-":
		r = c.Root().Reader
	default:
		if path == "" {
			path = defaultConfigFile
		}
		f, err := os.Open(path)
		if err != nil {
			return config.Config{}, fmt.Errorf("open config file %q: %w", path, err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}

	return config.Load(r, append([]config.LoadOption{config.WithVars(vars)}, opts...)...)
}

func parseVars(values []string) (map[string]string, error) {
	out := make(map[string]string, len(values))
	for _, raw := range values {
		name, value, ok := strings.Cut(raw, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("invalid --var %q: expected NAME=VALUE", raw)
		}

		if _, exists := out[name]; exists {
			return nil, fmt.Errorf("duplicate --var name %q", name)
		}
		out[name] = value
	}
	return out, nil
}

// mergeEnv merges secrets into the current environment.
// Secrets override existing environment variables with the same key.
func mergeEnv(current []string, secrets map[string]string) []string {
	env := make(map[string]string, len(current))
	for _, e := range current {
		if k, v, ok := strings.Cut(e, "="); ok {
			env[k] = v
		}
	}
	maps.Copy(env, secrets)
	result := make([]string, 0, len(env))
	for k, v := range env {
		result = append(result, k+"="+v)
	}
	return result
}

// shellQuote wraps a value in single quotes, escaping embedded single quotes.
// This produces output safe for POSIX shell sourcing.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
