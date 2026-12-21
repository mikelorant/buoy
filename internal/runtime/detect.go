package runtime

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
)

// Detect returns a Runtime for the preferred kind. An empty or "auto" kind
// tries Docker first, then Podman. A nil runner uses os/exec.
func Detect(ctx context.Context, preferred RuntimeKind, runner CommandRunner) (Runtime, error) {
	if runner == nil {
		runner = execCommandRunner{}
	}

	switch preferred {
	case KindDocker, KindPodman:
		if err := probe(ctx, runner, string(preferred)); err != nil {
			return nil, err
		}
		return newCLIRuntime(preferred, runner), nil
	case KindAuto, "":
		var errs []error
		for _, kind := range []RuntimeKind{KindDocker, KindPodman} {
			err := probe(ctx, runner, string(kind))
			if err == nil {
				return newCLIRuntime(kind, runner), nil
			}
			errs = append(errs, err)
		}
		return nil, fmt.Errorf("no container runtime available: %w", errors.Join(errs...))
	default:
		return nil, fmt.Errorf("unknown runtime %q (expected docker, podman or auto)", preferred)
	}
}

// probe verifies that the binary exists and its daemon answers `info`.
func probe(ctx context.Context, runner CommandRunner, bin string) error {
	if _, err := runner.Run(ctx, bin, "info"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("%s binary not found in PATH: %w", bin, err)
		}
		return fmt.Errorf("%s is not available (`%s info` failed): %w", bin, bin, err)
	}
	return nil
}
