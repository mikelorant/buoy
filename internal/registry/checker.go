// Package registry checks container images against their remote registries
// for newer semver tags or changed digests.
package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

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
	return c.checkOne(ctx, input, nil)
}

func (c *Checker) checkOne(ctx context.Context, input ImageInput, localRefs map[string]struct{}) CheckResult {
	start := time.Now()
	result := CheckResult{Reference: input.Reference}

	c.check(ctx, input, localRefs, &result)

	if result.Err != nil {
		result.Kind = semver.UpdateError
	}
	result.Duration = time.Since(start)
	return result
}

func (c *Checker) check(ctx context.Context, input ImageInput, localRefs map[string]struct{}, result *CheckResult) {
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
	if strings.HasPrefix(input.Reference, "localhost/") {
		// Podman assigns localhost/<name>@sha256:... RepoDigests to locally
		// built images; they have no remote registry to check against.
		result.Kind = semver.UpdateSkipped
		return
	}
	digests := localDigests(ref.Context(), input.RepoDigests)
	if len(digests) == 0 {
		// Without a local repo digest (for example locally built images),
		// there is no remote identity to check against.
		result.Kind = semver.UpdateSkipped
		return
	}
	result.CurrentDigest = digests[0]

	if _, isSemver := semver.ParseTag(result.CurrentTag); isSemver {
		tags, err := c.fetcher.List(ctx, ref.Context())
		if err != nil {
			if isRegistryNotFoundOrUnauthorized(err) {
				result.Kind = semver.UpdateSkipped
				result.Err = nil
				return
			}
			result.Err = fmt.Errorf("list tags for %s: %w", ref.Context().Name(), err)
			return
		}

		if bestTag, kind := semver.FindBestUpgrade(result.CurrentTag, tags); kind != semver.UpdateNone {
			newRef, err := name.ParseReference(replaceTag(input.Reference, bestTag))
			if err != nil {
				result.Err = fmt.Errorf("parse upgrade reference: %w", err)
				return
			}
			targetKey := normalizeRefKey(newRef)
			_, existsLocally := localRefs[targetKey]
			if !existsLocally || targetKey == "" || targetKey == normalizeRefKey(ref) {
				digest, err := c.fetcher.Head(ctx, newRef)
				if err != nil {
					if isRegistryNotFoundOrUnauthorized(err) {
						result.Kind = semver.UpdateSkipped
						result.Err = nil
						return
					}
					result.Err = fmt.Errorf("head %s: %w", newRef.Name(), err)
					return
				}

				result.LatestTag = bestTag
				result.NewReference = newRef.String()
				result.RemoteDigest = digest
				result.Kind = kind
				return
			}
		}
	}

	digest, err := c.fetcher.Head(ctx, ref)
	if err != nil {
		if isRegistryNotFoundOrUnauthorized(err) {
			result.Kind = semver.UpdateSkipped
			result.Err = nil
			return
		}
		result.Err = fmt.Errorf("head %s: %w", ref.Name(), err)
		return
	}
	result.RemoteDigest = digest

	if slices.Contains(digests, digest) {
		result.CurrentDigest = digest
		result.Kind = semver.UpdateNone
		return
	}
	result.Kind = semver.UpdateDigest
	result.NewReference = input.Reference
	return
}

// CheckAll checks inputs with up to concurrency parallel checks and returns
// the results in input order. onResult, when non-nil, is called once per
// completed check; calls are serialised so it needs no locking.
func (c *Checker) CheckAll(ctx context.Context, inputs []ImageInput, concurrency int, onResult func(CheckResult)) []CheckResult {
	if concurrency < 1 {
		concurrency = 1
	}

	localRefs := make(map[string]struct{}, len(inputs))
	for _, input := range inputs {
		ref, err := name.ParseReference(input.Reference)
		if err != nil {
			continue
		}
		if key := normalizeRefKey(ref); key != "" {
			localRefs[key] = struct{}{}
		}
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
				results[i] = c.checkOne(ctx, inputs[i], localRefs)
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

// normalizeRefKey returns a normalized "repository:tag" key for ref, or ""
// for digest-pinned references.
func normalizeRefKey(ref name.Reference) string {
	if _, pinned := ref.(name.Digest); pinned {
		return ""
	}
	return ref.Context().Name() + ":" + ref.Identifier()
}

// localDigests returns all non-empty "sha256:..." digests from repoDigests
// that belong to repo, preserving order.
func localDigests(repo name.Repository, repoDigests []string) []string {
	var digests []string
	for _, repoDigest := range repoDigests {
		repoName, digest, found := strings.Cut(repoDigest, "@")
		if !found || digest == "" {
			continue
		}
		parsed, err := name.NewRepository(repoName)
		if err != nil || parsed.Name() != repo.Name() {
			continue
		}
		digests = append(digests, digest)
	}
	return digests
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

// isRegistryNotFoundOrUnauthorized reports whether err indicates a missing
// repository/tag or missing registry authorization, which should be skipped
// rather than reported as a check error.
func isRegistryNotFoundOrUnauthorized(err error) bool {
	if err == nil {
		return false
	}

	var transportErr *transport.Error
	if errors.As(err, &transportErr) {
		switch transportErr.StatusCode {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
			return true
		}
	}

	msg := err.Error()
	for _, substr := range []string{
		"NAME_UNKNOWN",
		"UNAUTHORIZED",
		"DENIED",
		"status code 404",
		"status code 401",
		"status code 403",
	} {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}
