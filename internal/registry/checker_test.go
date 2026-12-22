package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/mikelorant/buoy/internal/semver"
)

const (
	digestOld = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	digestNew = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// fakeFetcher serves tags and digests from maps keyed by repository name and
// reference name respectively.
type fakeFetcher struct {
	tags      map[string][]string
	digests   map[string]string
	listErr   error
	headErr   error
	headDelay time.Duration

	mu        sync.Mutex
	headCalls []string
	listCalls []string

	active    atomic.Int32
	maxActive atomic.Int32
}

func (f *fakeFetcher) Head(ctx context.Context, ref name.Reference) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	n := f.active.Add(1)
	defer f.active.Add(-1)
	for {
		max := f.maxActive.Load()
		if n <= max || f.maxActive.CompareAndSwap(max, n) {
			break
		}
	}
	if f.headDelay > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(f.headDelay):
		}
	}

	f.mu.Lock()
	f.headCalls = append(f.headCalls, ref.Name())
	f.mu.Unlock()

	if f.headErr != nil {
		return "", f.headErr
	}
	digest, ok := f.digests[ref.Name()]
	if !ok {
		return "", fmt.Errorf("manifest unknown: %s", ref.Name())
	}
	return digest, nil
}

func (f *fakeFetcher) List(ctx context.Context, repo name.Repository) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.listCalls = append(f.listCalls, repo.Name())
	f.mu.Unlock()

	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.tags[repo.Name()], nil
}

func TestCheckOneSemverUpgrades(t *testing.T) {
	tests := []struct {
		name          string
		reference     string
		repoDigests   []string
		tags          []string
		digests       map[string]string
		wantKind      semver.UpdateKind
		wantLatestTag string
		wantNewRef    string
		wantCurrent   string
		wantRemote    string
	}{
		{
			name:        "major upgrade keeps suffix",
			reference:   "nextcloud:25.0.13-apache",
			repoDigests: []string{"nextcloud@" + digestOld},
			tags:        []string{"25.0.13-apache", "31.0.0-apache", "31.0.0-fpm", "32.0.0-rc1-apache", "latest"},
			digests: map[string]string{
				"index.docker.io/library/nextcloud:31.0.0-apache": digestNew,
			},
			wantKind:      semver.UpdateMajor,
			wantLatestTag: "31.0.0-apache",
			wantNewRef:    "nextcloud:31.0.0-apache",
			wantCurrent:   digestOld,
			wantRemote:    digestNew,
		},
		{
			name:        "minor upgrade with v prefix on registry host",
			reference:   "ghcr.io/immich-app/immich-server:v1.126.1",
			repoDigests: []string{"ghcr.io/immich-app/immich-server@" + digestOld},
			tags:        []string{"v1.126.1", "v1.127.0", "v1.127.0-rc1", "release"},
			digests: map[string]string{
				"ghcr.io/immich-app/immich-server:v1.127.0": digestNew,
			},
			wantKind:      semver.UpdateMinor,
			wantLatestTag: "v1.127.0",
			wantNewRef:    "ghcr.io/immich-app/immich-server:v1.127.0",
			wantCurrent:   digestOld,
			wantRemote:    digestNew,
		},
		{
			name:        "patch upgrade",
			reference:   "adguard/adguardhome:v0.107.56",
			repoDigests: []string{"adguard/adguardhome@" + digestOld},
			tags:        []string{"v0.107.56", "v0.107.57", "edge"},
			digests: map[string]string{
				"index.docker.io/adguard/adguardhome:v0.107.57": digestNew,
			},
			wantKind:      semver.UpdatePatch,
			wantLatestTag: "v0.107.57",
			wantNewRef:    "adguard/adguardhome:v0.107.57",
			wantCurrent:   digestOld,
			wantRemote:    digestNew,
		},
		{
			name:        "registry with port keeps host in new reference",
			reference:   "localhost:5000/app:1.0.0",
			repoDigests: []string{"localhost:5000/app@" + digestOld},
			tags:        []string{"1.0.0", "1.0.1"},
			digests: map[string]string{
				"localhost:5000/app:1.0.1": digestNew,
			},
			wantKind:      semver.UpdatePatch,
			wantLatestTag: "1.0.1",
			wantNewRef:    "localhost:5000/app:1.0.1",
			wantCurrent:   digestOld,
			wantRemote:    digestNew,
		},
		{
			name:        "semver upgrade with matching repo digest",
			reference:   "redis:7.0.0",
			repoDigests: []string{"redis@" + digestOld},
			tags:        []string{"7.0.0", "7.2.0"},
			digests: map[string]string{
				"index.docker.io/library/redis:7.2.0": digestNew,
			},
			wantKind:      semver.UpdateMinor,
			wantLatestTag: "7.2.0",
			wantNewRef:    "redis:7.2.0",
			wantCurrent:   digestOld,
			wantRemote:    digestNew,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := name.ParseReference(tt.reference)
			if err != nil {
				t.Fatal(err)
			}
			fetcher := &fakeFetcher{
				tags:    map[string][]string{ref.Context().Name(): tt.tags},
				digests: tt.digests,
			}

			got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
				Reference:   tt.reference,
				RepoDigests: tt.repoDigests,
			})

			if got.Err != nil {
				t.Fatalf("unexpected error: %v", got.Err)
			}
			if got.Kind != tt.wantKind {
				t.Errorf("Kind = %v, want %v", got.Kind, tt.wantKind)
			}
			if got.LatestTag != tt.wantLatestTag {
				t.Errorf("LatestTag = %q, want %q", got.LatestTag, tt.wantLatestTag)
			}
			if got.NewReference != tt.wantNewRef {
				t.Errorf("NewReference = %q, want %q", got.NewReference, tt.wantNewRef)
			}
			if got.RemoteDigest != tt.wantRemote {
				t.Errorf("RemoteDigest = %q, want %q", got.RemoteDigest, tt.wantRemote)
			}
			if got.CurrentDigest != tt.wantCurrent {
				t.Errorf("CurrentDigest = %q, want %q", got.CurrentDigest, tt.wantCurrent)
			}
			if got.Reference != tt.reference {
				t.Errorf("Reference = %q, want %q", got.Reference, tt.reference)
			}
			if got.Duration < 0 {
				t.Errorf("Duration = %v, want >= 0", got.Duration)
			}
		})
	}
}

func TestCheckOneCurrentTag(t *testing.T) {
	fetcher := &fakeFetcher{
		tags: map[string][]string{"index.docker.io/library/nextcloud": {"25.0.13-apache", "31.0.0-apache"}},
		digests: map[string]string{
			"index.docker.io/library/nextcloud:31.0.0-apache": digestNew,
		},
	}
	got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
		Reference:   "nextcloud:25.0.13-apache",
		RepoDigests: []string{"nextcloud@" + digestOld},
	})
	if got.CurrentTag != "25.0.13-apache" {
		t.Errorf("CurrentTag = %q, want 25.0.13-apache", got.CurrentTag)
	}
}

func TestCheckOneFloatingTagDigest(t *testing.T) {
	const remoteName = "index.docker.io/library/nginx:latest"

	tests := []struct {
		name         string
		reference    string
		repoDigests  []string
		remoteDigest string
		wantKind     semver.UpdateKind
		wantNewRef   string
		wantCurrent  string
	}{
		{
			name:         "digest mismatch",
			reference:    "nginx:latest",
			repoDigests:  []string{"nginx@" + digestOld},
			remoteDigest: digestNew,
			wantKind:     semver.UpdateDigest,
			wantNewRef:   "nginx:latest",
			wantCurrent:  digestOld,
		},
		{
			name:         "digest match",
			reference:    "nginx:latest",
			repoDigests:  []string{"nginx@" + digestNew},
			remoteDigest: digestNew,
			wantKind:     semver.UpdateNone,
			wantCurrent:  digestNew,
		},
		{
			name:         "untagged reference defaults to latest",
			reference:    "nginx",
			repoDigests:  []string{"nginx@" + digestOld},
			remoteDigest: digestNew,
			wantKind:     semver.UpdateDigest,
			wantNewRef:   "nginx",
			wantCurrent:  digestOld,
		},
		{
			name:         "uses repo digest of matching repository",
			reference:    "nginx:latest",
			repoDigests:  []string{"example.com/mirror/nginx@" + digestOld, "nginx@" + digestNew},
			remoteDigest: digestNew,
			wantKind:     semver.UpdateNone,
			wantCurrent:  digestNew,
		},
		{
			name:         "no local digest is skipped",
			reference:    "nginx:latest",
			remoteDigest: digestNew,
			wantKind:     semver.UpdateSkipped,
		},
		{
			name:         "only other repository digest is skipped",
			reference:    "nginx:latest",
			repoDigests:  []string{"example.com/mirror/nginx@" + digestOld},
			remoteDigest: digestNew,
			wantKind:     semver.UpdateSkipped,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := &fakeFetcher{digests: map[string]string{remoteName: tt.remoteDigest}}

			got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
				Reference:   tt.reference,
				RepoDigests: tt.repoDigests,
			})

			if got.Err != nil {
				t.Fatalf("unexpected error: %v", got.Err)
			}
			if got.Kind != tt.wantKind {
				t.Errorf("Kind = %v, want %v", got.Kind, tt.wantKind)
			}
			if got.NewReference != tt.wantNewRef {
				t.Errorf("NewReference = %q, want %q", got.NewReference, tt.wantNewRef)
			}
			if got.CurrentDigest != tt.wantCurrent {
				t.Errorf("CurrentDigest = %q, want %q", got.CurrentDigest, tt.wantCurrent)
			}
			if got.CurrentTag != "latest" || got.LatestTag != "latest" {
				t.Errorf("CurrentTag/LatestTag = %q/%q, want latest/latest", got.CurrentTag, got.LatestTag)
			}
			if len(fetcher.listCalls) != 0 {
				t.Errorf("List called %d times for non-semver tag, want 0", len(fetcher.listCalls))
			}
		})
	}
}

func TestCheckOneMultipleRepoDigests(t *testing.T) {
	const (
		remoteName     = "index.docker.io/library/alpine:latest"
		platformDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		indexDigest    = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		thirdDigest    = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)

	repoDigests := []string{
		"alpine@" + platformDigest,
		"alpine@" + indexDigest,
	}

	t.Run("matches second digest for same repo", func(t *testing.T) {
		fetcher := &fakeFetcher{digests: map[string]string{remoteName: indexDigest}}

		got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
			Reference:   "alpine:latest",
			RepoDigests: repoDigests,
		})

		if got.Err != nil {
			t.Fatalf("unexpected error: %v", got.Err)
		}
		if got.Kind != semver.UpdateNone {
			t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateNone)
		}
		if got.CurrentDigest != indexDigest {
			t.Errorf("CurrentDigest = %q, want %q", got.CurrentDigest, indexDigest)
		}
		if got.RemoteDigest != indexDigest {
			t.Errorf("RemoteDigest = %q, want %q", got.RemoteDigest, indexDigest)
		}
		if got.NewReference != "" {
			t.Errorf("NewReference = %q, want empty", got.NewReference)
		}
	})

	t.Run("reports digest update when remote matches neither digest", func(t *testing.T) {
		fetcher := &fakeFetcher{digests: map[string]string{remoteName: thirdDigest}}

		got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
			Reference:   "alpine:latest",
			RepoDigests: repoDigests,
		})

		if got.Err != nil {
			t.Fatalf("unexpected error: %v", got.Err)
		}
		if got.Kind != semver.UpdateDigest {
			t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateDigest)
		}
		if got.CurrentDigest != platformDigest {
			t.Errorf("CurrentDigest = %q, want %q", got.CurrentDigest, platformDigest)
		}
		if got.RemoteDigest != thirdDigest {
			t.Errorf("RemoteDigest = %q, want %q", got.RemoteDigest, thirdDigest)
		}
		if got.NewReference != "alpine:latest" {
			t.Errorf("NewReference = %q, want %q", got.NewReference, "alpine:latest")
		}
	})

	t.Run("ignores empty digest entries", func(t *testing.T) {
		fetcher := &fakeFetcher{digests: map[string]string{remoteName: indexDigest}}

		got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
			Reference:   "alpine:latest",
			RepoDigests: []string{"alpine@", "alpine@" + indexDigest},
		})

		if got.Err != nil {
			t.Fatalf("unexpected error: %v", got.Err)
		}
		if got.Kind != semver.UpdateNone {
			t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateNone)
		}
		if got.CurrentDigest != indexDigest {
			t.Errorf("CurrentDigest = %q, want %q", got.CurrentDigest, indexDigest)
		}

		skipped := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
			Reference:   "alpine:latest",
			RepoDigests: []string{"alpine@"},
		})
		if skipped.Kind != semver.UpdateSkipped {
			t.Errorf("Kind = %v, want %v", skipped.Kind, semver.UpdateSkipped)
		}
	})
}

func TestCheckOneSemverTagWithoutNewerVersion(t *testing.T) {
	const repo = "index.docker.io/library/redis"
	const remoteName = repo + ":7.2.0"

	tests := []struct {
		name         string
		repoDigests  []string
		remoteDigest string
		wantKind     semver.UpdateKind
		wantNewRef   string
		wantLists    int
		wantHeads    int
	}{
		{
			name:         "same digest",
			repoDigests:  []string{"redis@" + digestOld},
			remoteDigest: digestOld,
			wantKind:     semver.UpdateNone,
			wantLists:    1,
			wantHeads:    1,
		},
		{
			name:         "retagged digest",
			repoDigests:  []string{"redis@" + digestOld},
			remoteDigest: digestNew,
			wantKind:     semver.UpdateDigest,
			wantNewRef:   "redis:7.2.0",
			wantLists:    1,
			wantHeads:    1,
		},
		{
			name:         "no local digest is skipped",
			remoteDigest: digestNew,
			wantKind:     semver.UpdateSkipped,
			wantLists:    0,
			wantHeads:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := &fakeFetcher{
				tags:    map[string][]string{repo: {"7.0.0", "7.2.0", "7.4.0-rc1", "7.2.0-alpine"}},
				digests: map[string]string{remoteName: tt.remoteDigest},
			}

			got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
				Reference:   "redis:7.2.0",
				RepoDigests: tt.repoDigests,
			})

			if got.Err != nil {
				t.Fatalf("unexpected error: %v", got.Err)
			}
			if got.Kind != tt.wantKind {
				t.Errorf("Kind = %v, want %v", got.Kind, tt.wantKind)
			}
			if got.NewReference != tt.wantNewRef {
				t.Errorf("NewReference = %q, want %q", got.NewReference, tt.wantNewRef)
			}
			if got.LatestTag != "7.2.0" {
				t.Errorf("LatestTag = %q, want 7.2.0", got.LatestTag)
			}
			if len(fetcher.listCalls) != tt.wantLists {
				t.Errorf("List called %d times, want %d", len(fetcher.listCalls), tt.wantLists)
			}
			if len(fetcher.headCalls) != tt.wantHeads {
				t.Errorf("Head called %d times, want %d", len(fetcher.headCalls), tt.wantHeads)
			}
		})
	}
}

func TestCheckOneLocalSemverImageIsSkipped(t *testing.T) {
	tests := []struct {
		name        string
		reference   string
		repoDigests []string
	}{
		{
			name:      "empty repo digests",
			reference: "my-app:1.0.0",
		},
		{
			name:        "only other repository digest",
			reference:   "my-app:1.0.0",
			repoDigests: []string{"example.com/other/my-app@" + digestOld},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := &fakeFetcher{}

			got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
				Reference:   tt.reference,
				RepoDigests: tt.repoDigests,
			})

			if got.Err != nil {
				t.Fatalf("unexpected error: %v", got.Err)
			}
			if got.Kind != semver.UpdateSkipped {
				t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateSkipped)
			}
			if len(fetcher.listCalls)+len(fetcher.headCalls) != 0 {
				t.Errorf("registry was contacted for local image: list=%d head=%d", len(fetcher.listCalls), len(fetcher.headCalls))
			}
		})
	}
}

func TestCheckOnePodmanLocalhostIsSkipped(t *testing.T) {
	t.Run("localhost/ image with repo digests is skipped without contacting fetcher", func(t *testing.T) {
		fetcher := &fakeFetcher{}

		got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
			Reference:   "localhost/buoy:latest",
			RepoDigests: []string{"localhost/buoy@" + digestOld},
		})

		if got.Err != nil {
			t.Fatalf("unexpected error: %v", got.Err)
		}
		if got.Kind != semver.UpdateSkipped {
			t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateSkipped)
		}
		if got.CurrentTag != "latest" || got.LatestTag != "latest" {
			t.Errorf("CurrentTag/LatestTag = %q/%q, want latest/latest", got.CurrentTag, got.LatestTag)
		}
		if len(fetcher.listCalls)+len(fetcher.headCalls) != 0 {
			t.Errorf("registry was contacted for Podman localhost/ image: list=%d head=%d", len(fetcher.listCalls), len(fetcher.headCalls))
		}
	})

	t.Run("localhost with port remains a remote registry", func(t *testing.T) {
		fetcher := &fakeFetcher{
			tags: map[string][]string{"localhost:5000/app": {"1.0.0", "1.0.1"}},
			digests: map[string]string{
				"localhost:5000/app:1.0.1": digestNew,
			},
		}

		got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
			Reference:   "localhost:5000/app:1.0.0",
			RepoDigests: []string{"localhost:5000/app@" + digestOld},
		})

		if got.Err != nil {
			t.Fatalf("unexpected error: %v", got.Err)
		}
		if got.Kind != semver.UpdatePatch {
			t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdatePatch)
		}
		if got.LatestTag != "1.0.1" {
			t.Errorf("LatestTag = %q, want 1.0.1", got.LatestTag)
		}
		if len(fetcher.listCalls) != 1 || len(fetcher.headCalls) != 1 {
			t.Errorf("fetcher calls = (list=%d, head=%d), want (1, 1)", len(fetcher.listCalls), len(fetcher.headCalls))
		}
	})
}

func TestCheckOneRegistryNotFoundOrUnauthorizedIsSkipped(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		fetcher   *fakeFetcher
	}{
		{
			name:      "list 404 transport error",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: &transport.Error{StatusCode: http.StatusNotFound}},
		},
		{
			name:      "list 401 transport error",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: &transport.Error{StatusCode: http.StatusUnauthorized}},
		},
		{
			name:      "list 403 transport error",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: &transport.Error{StatusCode: http.StatusForbidden}},
		},
		{
			name:      "head 404 transport error for floating tag",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: &transport.Error{StatusCode: http.StatusNotFound}},
		},
		{
			name:      "head 401 transport error for floating tag",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: &transport.Error{StatusCode: http.StatusUnauthorized}},
		},
		{
			name:      "head 403 transport error for floating tag",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: &transport.Error{StatusCode: http.StatusForbidden}},
		},
		{
			name:      "head 404 transport error for upgrade target",
			reference: "nginx:1.0.0",
			fetcher: &fakeFetcher{
				tags:    map[string][]string{"index.docker.io/library/nginx": {"1.0.0", "1.1.0"}},
				headErr: &transport.Error{StatusCode: http.StatusNotFound},
			},
		},
		{
			name:      "list NAME_UNKNOWN string error",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: errors.New("NAME_UNKNOWN: repository name not known to registry")},
		},
		{
			name:      "head UNAUTHORIZED string error",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: errors.New("UNAUTHORIZED: authentication required")},
		},
		{
			name:      "head DENIED string error",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: errors.New("DENIED: requested access to the resource is denied")},
		},
		{
			name:      "list status code 404 string error",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: errors.New("GET https://example.com/v2/: unexpected status code 404 Not Found")},
		},
		{
			name:      "head status code 401 string error",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: errors.New("HEAD https://example.com/v2/: unexpected status code 401 Unauthorized")},
		},
		{
			name:      "head status code 403 string error",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: errors.New("HEAD https://example.com/v2/: unexpected status code 403 Forbidden")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewChecker(tt.fetcher).CheckOne(context.Background(), ImageInput{
				Reference:   tt.reference,
				RepoDigests: []string{"nginx@" + digestOld},
			})

			if got.Err != nil {
				t.Fatalf("Err = %v, want nil", got.Err)
			}
			if got.Kind != semver.UpdateSkipped {
				t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateSkipped)
			}
		})
	}
}

func TestCheckOneDigestPinnedReferenceIsSkipped(t *testing.T) {
	tests := []struct {
		name      string
		reference string
	}{
		{name: "digest only", reference: "nginx@" + digestOld},
		{name: "tag and digest", reference: "nginx:1.25@" + digestOld},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := &fakeFetcher{}

			got := NewChecker(fetcher).CheckOne(context.Background(), ImageInput{
				Reference: tt.reference,
			})

			if got.Err != nil {
				t.Fatalf("unexpected error: %v", got.Err)
			}
			if got.Kind != semver.UpdateSkipped {
				t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateSkipped)
			}
			if len(fetcher.headCalls)+len(fetcher.listCalls) != 0 {
				t.Errorf("registry was contacted for a pinned reference")
			}
		})
	}
}

func TestCheckOneErrors(t *testing.T) {
	registryDown := errors.New("registry unavailable")
	registryServerErr := &transport.Error{StatusCode: http.StatusInternalServerError}

	tests := []struct {
		name      string
		reference string
		fetcher   *fakeFetcher
		wantErr   error
	}{
		{
			name:      "invalid reference",
			reference: "NOT A VALID::REF",
			fetcher:   &fakeFetcher{},
		},
		{
			name:      "head error for floating tag",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: registryDown},
			wantErr:   registryDown,
		},
		{
			name:      "list error for semver tag",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: registryDown},
			wantErr:   registryDown,
		},
		{
			name:      "head error for upgrade target",
			reference: "nginx:1.0.0",
			fetcher: &fakeFetcher{
				tags:    map[string][]string{"index.docker.io/library/nginx": {"1.0.0", "1.1.0"}},
				headErr: registryDown,
			},
			wantErr: registryDown,
		},
		{
			name:      "list 500 transport error",
			reference: "nginx:1.0.0",
			fetcher:   &fakeFetcher{listErr: registryServerErr},
			wantErr:   registryServerErr,
		},
		{
			name:      "head 500 transport error",
			reference: "nginx:latest",
			fetcher:   &fakeFetcher{headErr: registryServerErr},
			wantErr:   registryServerErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewChecker(tt.fetcher).CheckOne(context.Background(), ImageInput{
				Reference:   tt.reference,
				RepoDigests: []string{"nginx@" + digestOld},
			})

			if got.Err == nil {
				t.Fatal("Err = nil, want error")
			}
			if tt.wantErr != nil && !errors.Is(got.Err, tt.wantErr) {
				t.Errorf("Err = %v, want it to wrap %v", got.Err, tt.wantErr)
			}
			if got.Kind != semver.UpdateError {
				t.Errorf("Kind = %v, want %v", got.Kind, semver.UpdateError)
			}
			if got.Reference != tt.reference {
				t.Errorf("Reference = %q, want %q", got.Reference, tt.reference)
			}
		})
	}
}

func TestCheckAll(t *testing.T) {
	const total = 12

	digests := map[string]string{}
	var inputs []ImageInput
	for i := range total {
		ref := fmt.Sprintf("example.com/app%d:latest", i)
		digests[ref] = digestNew
		repoDigest := digestNew
		if i%2 == 0 {
			repoDigest = digestOld
		}
		inputs = append(inputs, ImageInput{
			Reference:   ref,
			RepoDigests: []string{fmt.Sprintf("example.com/app%d@%s", i, repoDigest)},
		})
	}
	inputs = append(inputs, ImageInput{Reference: "NOT A VALID::REF"})

	fetcher := &fakeFetcher{digests: digests, headDelay: 20 * time.Millisecond}

	var callbacks []CheckResult
	results := NewChecker(fetcher).CheckAll(context.Background(), inputs, 4, func(r CheckResult) {
		// No locking here on purpose: CheckAll serialises callbacks.
		callbacks = append(callbacks, r)
	})

	if len(results) != len(inputs) {
		t.Fatalf("got %d results, want %d", len(results), len(inputs))
	}
	if len(callbacks) != len(inputs) {
		t.Errorf("callback called %d times, want %d", len(callbacks), len(inputs))
	}

	for i, r := range results[:total] {
		if r.Reference != inputs[i].Reference {
			t.Errorf("results[%d].Reference = %q, want %q (input order)", i, r.Reference, inputs[i].Reference)
		}
		want := semver.UpdateNone
		if i%2 == 0 {
			want = semver.UpdateDigest
		}
		if r.Kind != want {
			t.Errorf("results[%d].Kind = %v, want %v", i, r.Kind, want)
		}
	}
	if last := results[total]; last.Err == nil || last.Kind != semver.UpdateError {
		t.Errorf("invalid reference result = %+v, want error", last)
	}

	if max := fetcher.maxActive.Load(); max < 2 || max > 4 {
		t.Errorf("max concurrent Head calls = %d, want between 2 and 4", max)
	}
}

func TestCheckAllWithoutCallbackAndInvalidConcurrency(t *testing.T) {
	fetcher := &fakeFetcher{digests: map[string]string{"index.docker.io/library/nginx:latest": digestNew}}
	inputs := []ImageInput{{Reference: "nginx:latest", RepoDigests: []string{"nginx@" + digestOld}}}

	results := NewChecker(fetcher).CheckAll(context.Background(), inputs, 0, nil)

	if len(results) != 1 || results[0].Kind != semver.UpdateDigest {
		t.Errorf("results = %+v, want one UpdateDigest result", results)
	}
	if got := NewChecker(fetcher).CheckAll(context.Background(), nil, 3, nil); len(got) != 0 {
		t.Errorf("CheckAll(nil) = %v, want empty", got)
	}
}

func TestCheckAllCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fetcher := &fakeFetcher{
		tags:    map[string][]string{"index.docker.io/library/redis": {"7.0.0", "7.2.0"}},
		digests: map[string]string{"index.docker.io/library/nginx:latest": digestNew},
	}
	inputs := []ImageInput{
		{Reference: "nginx:latest", RepoDigests: []string{"nginx@" + digestOld}},
		{Reference: "redis:7.0.0", RepoDigests: []string{"redis@" + digestOld}},
	}

	var callbackCount int
	results := NewChecker(fetcher).CheckAll(ctx, inputs, 2, func(CheckResult) {
		callbackCount++
	})

	if len(results) != len(inputs) {
		t.Fatalf("got %d results, want %d", len(results), len(inputs))
	}
	if callbackCount != len(inputs) {
		t.Errorf("callback called %d times, want %d", callbackCount, len(inputs))
	}
	for i, got := range results {
		if got.Reference != inputs[i].Reference {
			t.Errorf("results[%d].Reference = %q, want %q", i, got.Reference, inputs[i].Reference)
		}
		if got.Kind != semver.UpdateError {
			t.Errorf("results[%d].Kind = %v, want %v", i, got.Kind, semver.UpdateError)
		}
		if !errors.Is(got.Err, context.Canceled) {
			t.Errorf("results[%d].Err = %v, want context.Canceled", i, got.Err)
		}
	}
}

func TestReplaceTag(t *testing.T) {
	tests := []struct {
		reference, tag, want string
	}{
		{"nextcloud:25.0.13-apache", "31.0.0-apache", "nextcloud:31.0.0-apache"},
		{"localhost:5000/app:1.0.0", "1.0.1", "localhost:5000/app:1.0.1"},
		{"ghcr.io/org/app:v1", "v2", "ghcr.io/org/app:v2"},
		{"localhost:5000/app", "1", "localhost:5000/app:1"},
	}
	for _, tt := range tests {
		if got := replaceTag(tt.reference, tt.tag); got != tt.want {
			t.Errorf("replaceTag(%q, %q) = %q, want %q", tt.reference, tt.tag, got, tt.want)
		}
	}
}

func TestNewCheckerDefaultsToOCIFetcher(t *testing.T) {
	if _, ok := NewChecker(nil).fetcher.(OCIFetcher); !ok {
		t.Errorf("NewChecker(nil).fetcher = %T, want OCIFetcher", NewChecker(nil).fetcher)
	}
}

func TestCheckAllSkipExistingLocalTag(t *testing.T) {
	const repo = "index.docker.io/library/debian"

	t.Run("skips semver upgrade when target tag exists locally and digest matches", func(t *testing.T) {
		fetcher := &fakeFetcher{
			tags: map[string][]string{repo: {"12", "13"}},
			digests: map[string]string{
				repo + ":12": digestOld,
				repo + ":13": digestNew,
			},
		}
		inputs := []ImageInput{
			{Reference: "debian:12", RepoDigests: []string{"debian@" + digestOld}},
			{Reference: "debian:13", RepoDigests: []string{"debian@" + digestNew}},
		}

		results := NewChecker(fetcher).CheckAll(context.Background(), inputs, 2, nil)
		if len(results) != 2 {
			t.Fatalf("got %d results, want 2", len(results))
		}

		got12 := results[0]
		if got12.Err != nil {
			t.Fatalf("debian:12 unexpected error: %v", got12.Err)
		}
		if got12.Kind != semver.UpdateNone {
			t.Errorf("debian:12 Kind = %v, want %v", got12.Kind, semver.UpdateNone)
		}
		if got12.LatestTag != "12" {
			t.Errorf("debian:12 LatestTag = %q, want %q", got12.LatestTag, "12")
		}
		if got12.NewReference != "" {
			t.Errorf("debian:12 NewReference = %q, want empty", got12.NewReference)
		}

		got13 := results[1]
		if got13.Err != nil {
			t.Fatalf("debian:13 unexpected error: %v", got13.Err)
		}
		if got13.Kind != semver.UpdateNone {
			t.Errorf("debian:13 Kind = %v, want %v", got13.Kind, semver.UpdateNone)
		}
	})

	t.Run("reports digest update when target tag exists locally and current tag digest changed", func(t *testing.T) {
		fetcher := &fakeFetcher{
			tags: map[string][]string{repo: {"12", "13"}},
			digests: map[string]string{
				repo + ":12": digestNew,
				repo + ":13": digestNew,
			},
		}
		inputs := []ImageInput{
			{Reference: "debian:12", RepoDigests: []string{"debian@" + digestOld}},
			{Reference: "debian:13", RepoDigests: []string{"debian@" + digestNew}},
		}

		results := NewChecker(fetcher).CheckAll(context.Background(), inputs, 2, nil)
		if len(results) != 2 {
			t.Fatalf("got %d results, want 2", len(results))
		}

		got12 := results[0]
		if got12.Err != nil {
			t.Fatalf("debian:12 unexpected error: %v", got12.Err)
		}
		if got12.Kind != semver.UpdateDigest {
			t.Errorf("debian:12 Kind = %v, want %v", got12.Kind, semver.UpdateDigest)
		}
		if got12.LatestTag != "12" {
			t.Errorf("debian:12 LatestTag = %q, want %q", got12.LatestTag, "12")
		}
		if got12.NewReference != "debian:12" {
			t.Errorf("debian:12 NewReference = %q, want %q", got12.NewReference, "debian:12")
		}
		if got12.RemoteDigest != digestNew {
			t.Errorf("debian:12 RemoteDigest = %q, want %q", got12.RemoteDigest, digestNew)
		}

		got13 := results[1]
		if got13.Kind != semver.UpdateNone {
			t.Errorf("debian:13 Kind = %v, want %v", got13.Kind, semver.UpdateNone)
		}
	})

	t.Run("upgrades both local tags when newer remote tag is not present locally", func(t *testing.T) {
		fetcher := &fakeFetcher{
			tags: map[string][]string{repo: {"12", "13", "14"}},
			digests: map[string]string{
				repo + ":14": digestNew,
			},
		}
		inputs := []ImageInput{
			{Reference: "debian:12", RepoDigests: []string{"debian@" + digestOld}},
			{Reference: "debian:13", RepoDigests: []string{"debian@" + digestOld}},
		}

		results := NewChecker(fetcher).CheckAll(context.Background(), inputs, 2, nil)
		if len(results) != 2 {
			t.Fatalf("got %d results, want 2", len(results))
		}

		for i, wantRef := range []string{"debian:12", "debian:13"} {
			got := results[i]
			if got.Err != nil {
				t.Fatalf("%s unexpected error: %v", wantRef, got.Err)
			}
			if got.Kind != semver.UpdateMajor {
				t.Errorf("%s Kind = %v, want %v", wantRef, got.Kind, semver.UpdateMajor)
			}
			if got.LatestTag != "14" {
				t.Errorf("%s LatestTag = %q, want %q", wantRef, got.LatestTag, "14")
			}
			if got.NewReference != "debian:14" {
				t.Errorf("%s NewReference = %q, want %q", wantRef, got.NewReference, "debian:14")
			}
			if got.RemoteDigest != digestNew {
				t.Errorf("%s RemoteDigest = %q, want %q", wantRef, got.RemoteDigest, digestNew)
			}
		}
	})

	t.Run("matches normalized repository names across registry aliases", func(t *testing.T) {
		fetcher := &fakeFetcher{
			tags: map[string][]string{repo: {"12", "13"}},
			digests: map[string]string{
				repo + ":12": digestOld,
				repo + ":13": digestNew,
			},
		}
		inputs := []ImageInput{
			{Reference: "debian:12", RepoDigests: []string{"debian@" + digestOld}},
			{Reference: "docker.io/library/debian:13", RepoDigests: []string{"docker.io/library/debian@" + digestNew}},
		}

		results := NewChecker(fetcher).CheckAll(context.Background(), inputs, 2, nil)
		if results[0].Kind != semver.UpdateNone {
			t.Errorf("debian:12 Kind = %v, want %v", results[0].Kind, semver.UpdateNone)
		}
		if results[0].LatestTag != "12" {
			t.Errorf("debian:12 LatestTag = %q, want %q", results[0].LatestTag, "12")
		}
	})
}
