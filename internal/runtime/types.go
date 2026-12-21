// Package runtime abstracts the local container runtimes (Docker and Podman)
// that buoy inspects and refreshes.
package runtime

import (
	"context"
	"errors"
	"os/exec"
	"strings"
)

// RuntimeKind identifies a container runtime.
type RuntimeKind string

const (
	// KindDocker selects the Docker CLI.
	KindDocker RuntimeKind = "docker"
	// KindPodman selects the Podman CLI.
	KindPodman RuntimeKind = "podman"
	// KindAuto picks the first healthy runtime, preferring Docker.
	KindAuto RuntimeKind = "auto"
)

// LocalImage is a single tagged image present on the local runtime.
// An image with several tags is represented by one LocalImage per tag.
type LocalImage struct {
	ID          string
	Reference   string // normalized repository:tag, e.g. nextcloud:25.0.13-apache
	Repository  string
	Tag         string
	RepoDigests []string
	Created     string
	Size        string
}

// ContainerInfo describes a container known to the runtime.
type ContainerInfo struct {
	ID      string
	Name    string
	Image   string
	ImageID string
	State   string
	Running bool
}

// RefreshResult reports the outcome of refreshing one image.
type RefreshResult struct {
	ImageRef            string
	ContainersRecreated []string
	Errors              []error
}

// CommandRunner executes an external command and returns its stdout.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Runtime is a container runtime that buoy can query and update.
type Runtime interface {
	Kind() RuntimeKind
	ListImages(ctx context.Context) ([]LocalImage, error)
	ListContainers(ctx context.Context) ([]ContainerInfo, error)
	ContainersForImage(ctx context.Context, img LocalImage) ([]ContainerInfo, error)
	PullImage(ctx context.Context, ref string) error
	RecreateContainer(ctx context.Context, c ContainerInfo, newImageRef string) error
}

// execCommandRunner is the default CommandRunner backed by os/exec.
type execCommandRunner struct{}

// Run executes the command, returning stdout. On failure the returned error
// includes the command's stderr when available.
func (execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return out, &commandError{err: err, stderr: string(ee.Stderr)}
		}
		return out, err
	}
	return out, nil
}

// commandError wraps a command failure together with its stderr output.
type commandError struct {
	err    error
	stderr string
}

func (e *commandError) Error() string { return e.err.Error() + ": " + strings.TrimSpace(e.stderr) }

func (e *commandError) Unwrap() error { return e.err }
