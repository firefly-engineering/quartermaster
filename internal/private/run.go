package private

import (
	"context"
	"errors"
	"fmt"

	"github.com/firefly-engineering/quartermaster/internal/command"
	"github.com/firefly-engineering/quartermaster/internal/tracker"
)

// run is the executable named name at path run directly, in dir, with env as its whole
// environment. A path of "" is a command that was not found, which every run reports. A run that
// exits non-zero returns an error carrying what the command wrote to standard error.
func run(ctx context.Context, name, path, dir string, env, args []string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("%s not found on PATH", name)
	}
	out, err := command.Run(ctx, path, dir, env, args)
	if exit := (*command.ExitError)(nil); errors.As(err, &exit) {
		return nil, errors.New(exit.Message())
	}
	return out, err
}

// GitRunner is a [Git] for the git at path ("" when not found), run with env.
func GitRunner(path string, env []string) Git {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		return run(ctx, "git", path, "", env, args)
	}
}

// BeadworkRunner is a [tracker.BeadworkRunner] for the bw at path ("" when not found), run with
// env in the directory each call names.
func BeadworkRunner(path string, env []string) tracker.BeadworkRunner {
	return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		return run(ctx, "bw", path, dir, env, args)
	}
}

// Checkouts is a [tracker.Checkout] over dirs, each private project's main checkout by
// `owner/repo`. A project not in dirs has no private tracker, which it reports.
func Checkouts(dirs map[string]string) tracker.Checkout {
	return func(project string) (string, error) {
		dir, ok := dirs[project]
		if !ok || dir == "" {
			return "", fmt.Errorf("no private tracker with a checkout is configured for %s", project)
		}
		return dir, nil
	}
}
