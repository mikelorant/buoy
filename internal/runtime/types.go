// Package runtime abstracts the local container runtimes (Docker and Podman)
// that buoy inspects and refreshes.
package runtime

import (
	"bufio"
	"context"
	"errors"
	"io"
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

// PullProgress reports incremental progress while pulling an image.
type PullProgress struct {
	ImageRef          string
	LayerID           string
	Status            string
	LayerCurrentBytes int64
	LayerTotalBytes   int64
	TotalDownloaded   int64
	TotalBytes        int64
	LayersDone        int
	LayersTotal       int
}

// CommandRunner executes an external command and returns its stdout.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// StreamingRunner is an optional CommandRunner extension that streams combined
// stdout and stderr lines while the command runs.
type StreamingRunner interface {
	Stream(ctx context.Context, onLine func(string), name string, args ...string) error
}

// Runtime is a container runtime that buoy can query and update.
type Runtime interface {
	Kind() RuntimeKind
	ListImages(ctx context.Context) ([]LocalImage, error)
	ListContainers(ctx context.Context) ([]ContainerInfo, error)
	ContainersForImage(ctx context.Context, img LocalImage) ([]ContainerInfo, error)
	PullImage(ctx context.Context, ref string) error
	PullImageWithProgress(ctx context.Context, ref string, onProgress func(PullProgress)) error
	DeleteImage(ctx context.Context, ref string) error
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

// Stream executes the command and invokes onLine for each line of combined
// stdout and stderr output (splitting on both '\n' and '\r').
func (execCommandRunner) Stream(ctx context.Context, onLine func(string), name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return err
	}

	waitCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = pw.Close()
		waitCh <- err
	}()

	var tail []string
	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	scanner.Split(scanLinesOrCR)
	for scanner.Scan() {
		line := scanner.Text()
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			if len(tail) >= 10 {
				tail = append(tail[1:], trimmed)
			} else {
				tail = append(tail, trimmed)
			}
			if onLine != nil {
				onLine(line)
			}
		}
	}
	scanErr := scanner.Err()
	_ = pr.Close()

	waitErr := <-waitCh
	if waitErr != nil {
		if len(tail) > 0 {
			return &commandError{err: waitErr, stderr: strings.Join(tail, "\n")}
		}
		return waitErr
	}
	return scanErr
}

func scanLinesOrCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		if b == '\n' || b == '\r' {
			if b == '\r' && i+1 < len(data) && data[i+1] == '\n' {
				return i + 2, data[:i], nil
			}
			return i + 1, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// commandError wraps a command failure together with its stderr output.
type commandError struct {
	err    error
	stderr string
}

func (e *commandError) Error() string { return e.err.Error() + ": " + strings.TrimSpace(e.stderr) }

func (e *commandError) Unwrap() error { return e.err }
