package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/kahlstrm/secret-injector/pkg/config"
	"github.com/kahlstrm/secret-injector/pkg/loader"
)

const timeoutEnv = "SECRET_INJECTOR_TIMEOUT"

func timeoutFlag() *cli.DurationFlag {
	return &cli.DurationFlag{
		Name:    "timeout",
		Usage:   "give up resolving secrets after this long, such as 30s or 2m (default: no limit)",
		Sources: cli.EnvVars(timeoutEnv),
		// Checked while the flags are parsed, so an invalid limit stops the run
		// even when there turns out to be nothing to resolve.
		Validator: func(timeout time.Duration) error {
			if timeout < 0 {
				return errors.New("the timeout must not be negative")
			}
			return nil
		},
	}
}

// resolveAll resolves cfg within the --timeout of c, if one is set. Without a
// limit, resolution is bounded only by each backend's per-request timeouts and
// retries, which adds up with the number of secrets. The limit ends requests;
// it does not interrupt a backend that blocks reading a local file.
func resolveAll(ctx context.Context, c *cli.Command, registry *loader.Registry, cfg config.Config) (map[string]string, error) {
	timeout := c.Duration("timeout")
	if timeout == 0 {
		return registry.ResolveAll(ctx, cfg)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	values, err := registry.ResolveAll(ctx, cfg)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("resolving secrets did not finish within the %s timeout: %w", timeout, err)
	}
	return values, err
}
