// Package registry checks container images against their remote registries
// for newer semver tags or changed digests.
package registry

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/mikelorant/buoy/internal/semver"
)

// ImageInput is a local image to check.
type ImageInput struct {
	// Reference is the image reference as the user wrote it, for example
	// "nextcloud:25.0.13-apache".
	Reference string
	// RepoDigests are the local image's repo digests, for example
	// "nextcloud@sha256:...".
	RepoDigests []string
}

// CheckResult is the outcome of checking one image.
type CheckResult struct {
	Reference string
	// CurrentTag is the tag of Reference ("latest" when none was given).
	CurrentTag string
	// LatestTag is the newest matching semver tag for semver updates, and the
	// same as CurrentTag for digest updates.
	LatestTag string
	// NewReference is the full reference to pull when an update exists.
	NewReference string
	// CurrentDigest is the local digest for the checked repository, in the
	// form "sha256:...".
	CurrentDigest string
	// RemoteDigest is the registry digest of the tag that would be pulled.
	RemoteDigest string
	Kind         semver.UpdateKind
	Duration     time.Duration
	Err          error
}

// Fetcher reads from a container registry.
type Fetcher interface {
	// Head returns the manifest digest ("sha256:...") for ref.
	Head(ctx context.Context, ref name.Reference) (string, error)
	// List returns all tags of repo.
	List(ctx context.Context, repo name.Repository) ([]string, error)
}

// OCIFetcher is a Fetcher backed by go-containerregistry that authenticates
// with the default keychain (for example ~/.docker/config.json).
type OCIFetcher struct{}

// Head returns the manifest digest for ref using a HEAD request.
func (OCIFetcher) Head(ctx context.Context, ref name.Reference) (string, error) {
	desc, err := remote.Head(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
	)
	if err != nil {
		return "", err
	}
	return desc.Digest.String(), nil
}

// List returns all tags of repo.
func (OCIFetcher) List(ctx context.Context, repo name.Repository) ([]string, error) {
	return remote.List(repo,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
	)
}

// Checker checks images for updates.
type Checker struct {
	fetcher Fetcher
}

// NewChecker returns a Checker using fetcher, or an OCIFetcher when fetcher
// is nil.
func NewChecker(fetcher Fetcher) *Checker {
	if fetcher == nil {
		fetcher = OCIFetcher{}
	}
	return &Checker{fetcher: fetcher}
}

// CheckOne checks a single image. Failures are reported in CheckResult.Err
// with Kind set to semver.UpdateError.
func (c *Checker) CheckOne(ctx context.Context, input ImageInput) CheckResult {
	start := time.Now()
	result := CheckResult{Reference: input.Reference}

	c.check(ctx, input, &result)

	if result.Err != nil {
		result.Kind = semver.UpdateError
	}
	result.Duration = time.Since(start)
	return result
}

func (c *Checker) check(ctx context.Context, input ImageInput, result *CheckResult) {
	ref, err := name.ParseReference(input.Reference)
	if err != nil {
		result.Err = fmt.Errorf("parse reference %q: %w", input.Reference, err)
		return
	}

	if _, pinned := ref.(name.Digest); pinned {
		result.Kind = semver.UpdateSkipped
		return
	}

	result.CurrentTag = ref.Identifier()
	result.LatestTag = result.CurrentTag
	result.CurrentDigest = localDigest(ref.Context(), input.RepoDigests)

	if _, isSemver := semver.ParseTag(result.CurrentTag); isSemver {
		tags, err := c.fetcher.List(ctx, ref.Context())
		if err != nil {
			result.Err = fmt.Errorf("list tags for %s: %w", ref.Context().Name(), err)
			return
		}

		if bestTag, kind := semver.FindBestUpgrade(result.CurrentTag, tags); kind != semver.UpdateNone {
			newRef, err := name.ParseReference(replaceTag(input.Reference, bestTag))
			if err != nil {
				result.Err = fmt.Errorf("parse upgrade reference: %w", err)
				return
			}
			digest, err := c.fetcher.Head(ctx, newRef)
			if err != nil {
				result.Err = fmt.Errorf("head %s: %w", newRef.Name(), err)
				return
			}

			result.LatestTag = bestTag
			result.NewReference = newRef.String()
			result.RemoteDigest = digest
			result.Kind = kind
			return
		}

		if result.CurrentDigest == "" {
			result.Kind = semver.UpdateNone
			return
		}
	} else if result.CurrentDigest == "" {
		// Without a local digest there is nothing to compare the tag against.
		result.Kind = semver.UpdateSkipped
		return
	}

	digest, err := c.fetcher.Head(ctx, ref)
	if err != nil {
		result.Err = fmt.Errorf("head %s: %w", ref.Name(), err)
		return
	}
	result.RemoteDigest = digest

	if digest != result.CurrentDigest {
		result.Kind = semver.UpdateDigest
		result.NewReference = input.Reference
		return
	}
	result.Kind = semver.UpdateNone
}

// CheckAll checks inputs with up to concurrency parallel checks and returns
// the results in input order. onResult, when non-nil, is called once per
// completed check; calls are serialised so it needs no locking.
func (c *Checker) CheckAll(ctx context.Context, inputs []ImageInput, concurrency int, onResult func(CheckResult)) []CheckResult {
	if concurrency < 1 {
		concurrency = 1
	}

	results := make([]CheckResult, len(inputs))
	indexes := make(chan int)

	var (
		wg       sync.WaitGroup
		callback sync.Mutex
	)
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indexes {
				results[i] = c.CheckOne(ctx, inputs[i])
				if onResult != nil {
					callback.Lock()
					onResult(results[i])
					callback.Unlock()
				}
			}
		}()
	}

	for i := range inputs {
		indexes <- i
	}
	close(indexes)
	wg.Wait()

	return results
}

// localDigest returns the "sha256:..." digest from repoDigests that belongs
// to repo, or "" when none does.
func localDigest(repo name.Repository, repoDigests []string) string {
	for _, repoDigest := range repoDigests {
		repoName, digest, found := strings.Cut(repoDigest, "@")
		if !found {
			continue
		}
		parsed, err := name.NewRepository(repoName)
		if err != nil || parsed.Name() != repo.Name() {
			continue
		}
		return digest
	}
	return ""
}

// replaceTag returns reference with its tag replaced by tag, preserving the
// registry and repository exactly as written.
func replaceTag(reference, tag string) string {
	lastSlash := strings.LastIndex(reference, "/")
	if colon := strings.LastIndex(reference, ":"); colon > lastSlash {
		reference = reference[:colon]
	}
	return reference + ":" + tag
}
