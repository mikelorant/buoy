package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeResponse struct {
	out string
	err error
}

// fakeRunner answers commands from a map keyed by the full command line and
// records every call. Unknown commands fail.
type fakeRunner struct {
	responses map[string]fakeResponse
	calls     []string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, line)
	if resp, ok := f.responses[line]; ok {
		return []byte(resp.out), resp.err
	}
	return nil, errors.New("unexpected command: " + line)
}

func (f *fakeRunner) callWithPrefix(prefix string) (string, bool) {
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return c, true
		}
	}
	return "", false
}

func TestDetect(t *testing.T) {
	ok := fakeResponse{out: "info"}
	notFound := fakeResponse{err: exec.ErrNotFound}
	daemonDown := fakeResponse{err: errors.New("Cannot connect to the Docker daemon")}

	tests := []struct {
		name      string
		preferred RuntimeKind
		responses map[string]fakeResponse
		want      RuntimeKind
		wantErr   string
	}{
		{
			name:      "auto prefers docker when healthy",
			preferred: KindAuto,
			responses: map[string]fakeResponse{"docker info": ok, "podman info": ok},
			want:      KindDocker,
		},
		{
			name:      "empty preference behaves as auto",
			preferred: "",
			responses: map[string]fakeResponse{"docker info": ok, "podman info": ok},
			want:      KindDocker,
		},
		{
			name:      "auto falls back to podman when docker daemon is down",
			preferred: KindAuto,
			responses: map[string]fakeResponse{"docker info": daemonDown, "podman info": ok},
			want:      KindPodman,
		},
		{
			name:      "auto falls back to podman when docker is missing",
			preferred: KindAuto,
			responses: map[string]fakeResponse{"docker info": notFound, "podman info": ok},
			want:      KindPodman,
		},
		{
			name:      "explicit podman is used even if docker is healthy",
			preferred: KindPodman,
			responses: map[string]fakeResponse{"docker info": ok, "podman info": ok},
			want:      KindPodman,
		},
		{
			name:      "explicit docker fails without falling back",
			preferred: KindDocker,
			responses: map[string]fakeResponse{"docker info": daemonDown, "podman info": ok},
			wantErr:   "docker is not available",
		},
		{
			name:      "explicit runtime with missing binary",
			preferred: KindPodman,
			responses: map[string]fakeResponse{"podman info": notFound},
			wantErr:   "podman binary not found",
		},
		{
			name:      "neither available",
			preferred: KindAuto,
			responses: map[string]fakeResponse{"docker info": notFound, "podman info": daemonDown},
			wantErr:   "no container runtime available",
		},
		{
			name:      "unknown kind",
			preferred: "lxc",
			responses: map[string]fakeResponse{},
			wantErr:   `unknown runtime "lxc"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, err := Detect(context.Background(), tt.preferred, &fakeRunner{responses: tt.responses})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Detect() error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Detect() unexpected error: %v", err)
			}
			if rt.Kind() != tt.want {
				t.Errorf("Kind() = %q, want %q", rt.Kind(), tt.want)
			}
		})
	}
}

func TestDetectAutoReportsBothFailures(t *testing.T) {
	runner := &fakeRunner{responses: map[string]fakeResponse{
		"docker info": {err: exec.ErrNotFound},
		"podman info": {err: errors.New("podman machine not running")},
	}}
	_, err := Detect(context.Background(), KindAuto, runner)
	if err == nil {
		t.Fatal("Detect() expected error")
	}
	for _, want := range []string{"docker binary not found", "podman machine not running"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

const (
	imagesCmdDocker = "docker images --digests --no-trunc --format json"
	imagesCmdPodman = "podman images --digests --no-trunc --format json"
	psCmdDocker     = "docker ps -a --no-trunc --format json"
	psCmdPodman     = "podman ps -a --no-trunc --format json"
)

func newTestRuntime(kind RuntimeKind, responses map[string]fakeResponse) (*cliRuntime, *fakeRunner) {
	runner := &fakeRunner{responses: responses}
	rt := newCLIRuntime(kind, runner)
	rt.now = func() time.Time { return time.Unix(1700000000, 0) }
	return rt, runner
}

func TestListImagesDockerNDJSON(t *testing.T) {
	out := `{"Containers":"N/A","CreatedAt":"2023-05-01 10:00:00 +0000 UTC","Digest":"sha256:d1","ID":"sha256:aaa","Repository":"nextcloud","Size":"512MB","Tag":"25.0.13-apache"}
{"Containers":"N/A","CreatedAt":"2023-05-01 10:00:00 +0000 UTC","Digest":"sha256:d2","ID":"sha256:aaa","Repository":"nextcloud","Size":"512MB","Tag":"latest"}
{"CreatedAt":"2023-04-01 10:00:00 +0000 UTC","Digest":"\u003cnone\u003e","ID":"sha256:bbb","Repository":"\u003cnone\u003e","Tag":"\u003cnone\u003e"}
{"CreatedAt":"2023-03-01 10:00:00 +0000 UTC","Digest":"\u003cnone\u003e","ID":"sha256:ccc","Repository":"registry.example.com:5000/team/app","Tag":"1.0"}
`
	rt, _ := newTestRuntime(KindDocker, map[string]fakeResponse{imagesCmdDocker: {out: out}})

	got, err := rt.ListImages(context.Background())
	if err != nil {
		t.Fatalf("ListImages() error: %v", err)
	}
	want := []LocalImage{
		{
			ID: "sha256:aaa", Reference: "nextcloud:25.0.13-apache", Repository: "nextcloud", Tag: "25.0.13-apache",
			RepoDigests: []string{"nextcloud@sha256:d1"}, Created: "2023-05-01 10:00:00 +0000 UTC", Size: "512MB",
		},
		{
			ID: "sha256:aaa", Reference: "nextcloud:latest", Repository: "nextcloud", Tag: "latest",
			RepoDigests: []string{"nextcloud@sha256:d2"}, Created: "2023-05-01 10:00:00 +0000 UTC", Size: "512MB",
		},
		{
			ID: "sha256:ccc", Reference: "registry.example.com:5000/team/app:1.0",
			Repository: "registry.example.com:5000/team/app", Tag: "1.0", Created: "2023-03-01 10:00:00 +0000 UTC",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListImages() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestListImagesPodmanArray(t *testing.T) {
	out := `[
 {"Id":"aaa","RepoTags":["docker.io/library/nextcloud:25.0.13-apache","docker.io/library/nextcloud:25"],
  "RepoDigests":["docker.io/library/nextcloud@sha256:d1"],"Created":1682935200,"CreatedAt":"","Size":123456789},
 {"Id":"bbb","RepoTags":null,"RepoDigests":[],"Created":1680000000,"Size":456},
 {"Id":"ccc","RepoTags":["\u003cnone\u003e:\u003cnone\u003e"],"Created":1680000000},
 {"Id":"ddd","RepoTags":["ghcr.io/org/tool:v2"],"RepoDigests":["ghcr.io/org/tool@sha256:d4"],"CreatedAt":"2023-02-01T00:00:00Z","Size":0},
 {"Id":"eee","RepoTags":["alpine:3.19"],"CreatedAt":"2023-02-01T00:00:00Z"},
 {"Id":"fff","RepoTags":["busybox:1.36"],"CreatedAt":"2023-02-01T00:00:00Z","VirtualSize":1234567890}
]`
	rt, _ := newTestRuntime(KindPodman, map[string]fakeResponse{imagesCmdPodman: {out: out}})

	got, err := rt.ListImages(context.Background())
	if err != nil {
		t.Fatalf("ListImages() error: %v", err)
	}
	created := time.Unix(1682935200, 0).UTC().Format(time.RFC3339)
	want := []LocalImage{
		{
			ID: "aaa", Reference: "nextcloud:25.0.13-apache", Repository: "nextcloud", Tag: "25.0.13-apache",
			RepoDigests: []string{"nextcloud@sha256:d1"}, Created: created, Size: "123MB",
		},
		{
			ID: "aaa", Reference: "nextcloud:25", Repository: "nextcloud", Tag: "25",
			RepoDigests: []string{"nextcloud@sha256:d1"}, Created: created, Size: "123MB",
		},
		{
			ID: "ddd", Reference: "ghcr.io/org/tool:v2", Repository: "ghcr.io/org/tool", Tag: "v2",
			RepoDigests: []string{"ghcr.io/org/tool@sha256:d4"}, Created: "2023-02-01T00:00:00Z", Size: "0B",
		},
		{
			ID: "eee", Reference: "alpine:3.19", Repository: "alpine", Tag: "3.19",
			Created: "2023-02-01T00:00:00Z",
		},
		{
			ID: "fff", Reference: "busybox:1.36", Repository: "busybox", Tag: "1.36",
			Created: "2023-02-01T00:00:00Z", Size: "1.23GB",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListImages() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestListImagesDeduplicatesByIDAndReference(t *testing.T) {
	t.Run("docker merges digests for duplicate ID and Reference while keeping distinct tags separate", func(t *testing.T) {
		out := `{"CreatedAt":"2023-05-01 10:00:00 +0000 UTC","Digest":"sha256:0f95","ID":"sha256:95841b52afcc","Repository":"python","Size":"50MB","Tag":"3-alpine"}
{"CreatedAt":"2023-05-01 10:00:00 +0000 UTC","Digest":"sha256:a0f2","ID":"sha256:95841b52afcc","Repository":"python","Size":"50MB","Tag":"3-alpine"}
{"CreatedAt":"2023-05-01 10:00:00 +0000 UTC","Digest":"sha256:0f95","ID":"sha256:95841b52afcc","Repository":"docker.io/library/python","Size":"50MB","Tag":"3-alpine"}
{"CreatedAt":"2023-05-02 10:00:00 +0000 UTC","Digest":"sha256:b111","ID":"sha256:other","Repository":"repo","Size":"10MB","Tag":"1.0"}
{"CreatedAt":"2023-05-01 10:00:00 +0000 UTC","Digest":"sha256:c222","ID":"sha256:95841b52afcc","Repository":"python","Size":"50MB","Tag":"latest"}
{"CreatedAt":"2023-05-03 10:00:00 +0000 UTC","Digest":"sha256:d333","ID":"sha256:shared","Repository":"repo","Size":"20MB","Tag":"1.0"}
{"CreatedAt":"2023-05-03 10:00:00 +0000 UTC","Digest":"sha256:d333","ID":"sha256:shared","Repository":"repo","Size":"20MB","Tag":"latest"}
`
		rt, _ := newTestRuntime(KindDocker, map[string]fakeResponse{imagesCmdDocker: {out: out}})

		got, err := rt.ListImages(context.Background())
		if err != nil {
			t.Fatalf("ListImages() error: %v", err)
		}
		want := []LocalImage{
			{
				ID: "sha256:95841b52afcc", Reference: "python:3-alpine", Repository: "python", Tag: "3-alpine",
				RepoDigests: []string{"python@sha256:0f95", "python@sha256:a0f2"},
				Created:     "2023-05-01 10:00:00 +0000 UTC", Size: "50MB",
			},
			{
				ID: "sha256:other", Reference: "repo:1.0", Repository: "repo", Tag: "1.0",
				RepoDigests: []string{"repo@sha256:b111"},
				Created:     "2023-05-02 10:00:00 +0000 UTC", Size: "10MB",
			},
			{
				ID: "sha256:95841b52afcc", Reference: "python:latest", Repository: "python", Tag: "latest",
				RepoDigests: []string{"python@sha256:c222"},
				Created:     "2023-05-01 10:00:00 +0000 UTC", Size: "50MB",
			},
			{
				ID: "sha256:shared", Reference: "repo:1.0", Repository: "repo", Tag: "1.0",
				RepoDigests: []string{"repo@sha256:d333"},
				Created:     "2023-05-03 10:00:00 +0000 UTC", Size: "20MB",
			},
			{
				ID: "sha256:shared", Reference: "repo:latest", Repository: "repo", Tag: "latest",
				RepoDigests: []string{"repo@sha256:d333"},
				Created:     "2023-05-03 10:00:00 +0000 UTC", Size: "20MB",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ListImages() =\n%+v\nwant\n%+v", got, want)
		}
	})

	t.Run("deduplicates RepoDigests within a single record and across duplicate records", func(t *testing.T) {
		out := `[
 {"Id":"sha256:aaa","RepoTags":["docker.io/library/repo:1.0","repo:latest"],"RepoDigests":["docker.io/library/repo@sha256:d1","repo@sha256:d1","repo@sha256:d2"],"CreatedAt":"2023-05-01T00:00:00Z","Size":1000},
 {"Id":"sha256:aaa","RepoTags":["repo:1.0"],"RepoDigests":["repo@sha256:d2","repo@sha256:d3"],"CreatedAt":"2023-05-01T00:00:00Z","Size":1000}
]`
		rt, _ := newTestRuntime(KindPodman, map[string]fakeResponse{imagesCmdPodman: {out: out}})

		got, err := rt.ListImages(context.Background())
		if err != nil {
			t.Fatalf("ListImages() error: %v", err)
		}
		want := []LocalImage{
			{
				ID: "sha256:aaa", Reference: "repo:1.0", Repository: "repo", Tag: "1.0",
				RepoDigests: []string{"repo@sha256:d1", "repo@sha256:d2", "repo@sha256:d3"},
				Created:     "2023-05-01T00:00:00Z", Size: "1kB",
			},
			{
				ID: "sha256:aaa", Reference: "repo:latest", Repository: "repo", Tag: "latest",
				RepoDigests: []string{"repo@sha256:d1", "repo@sha256:d2"},
				Created:     "2023-05-01T00:00:00Z", Size: "1kB",
			},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("ListImages() =\n%+v\nwant\n%+v", got, want)
		}
	})
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		n    int64
		want string
	}{
		{n: -10, want: "0B"},
		{n: 0, want: "0B"},
		{n: 512, want: "512B"},
		{n: 999, want: "999B"},
		{n: 1000, want: "1kB"},
		{n: 1500, want: "1.5kB"},
		{n: 999500, want: "1MB"},
		{n: 2_000_000, want: "2MB"},
		{n: 8_660_000, want: "8.66MB"},
		{n: 23_000_000, want: "23MB"},
		{n: 39_600_000, want: "39.6MB"},
		{n: 98_400_000, want: "98.4MB"},
		{n: 101_000_000, want: "101MB"},
		{n: 123_456_789, want: "123MB"},
		{n: 214_000_000, want: "214MB"},
		{n: 849_000_000, want: "849MB"},
		{n: 999_500_000, want: "1GB"},
		{n: 1_234_567_890, want: "1.23GB"},
		{n: 1_500_000_000, want: "1.5GB"},
		{n: 1_540_000_000, want: "1.54GB"},
		{n: 999_500_000_000, want: "1TB"},
		{n: 1_500_000_000_000, want: "1.5TB"},
		{n: 999_500_000_000_000, want: "1000TB"},
	}
	for _, tt := range tests {
		if got := FormatBytes(tt.n); got != tt.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestFormatImageSize(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{raw: "", want: ""},
		{raw: "   ", want: ""},
		{raw: " 234MB ", want: "234MB"},
		{raw: "512MB", want: "512MB"},
		{raw: "-1", want: "-1"},
		{raw: "0", want: "0B"},
		{raw: "512", want: "512B"},
		{raw: "1500", want: "1.5kB"},
		{raw: "8660000", want: "8.66MB"},
		{raw: "23000000", want: "23MB"},
		{raw: "39600000", want: "39.6MB"},
		{raw: "123456789", want: "123MB"},
		{raw: "1234567890", want: "1.23GB"},
		{raw: "1500000000000", want: "1.5TB"},
	}
	for _, tt := range tests {
		if got := formatImageSize(tt.raw); got != tt.want {
			t.Errorf("formatImageSize(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestParseImageSize(t *testing.T) {
	tests := []struct {
		in     string
		want   int64
		wantOK bool
	}{
		{in: "0B", want: 0, wantOK: true},
		{in: "512B", want: 512, wantOK: true},
		{in: "234kB", want: 234_000, wantOK: true},
		{in: "1.5kB", want: 1_500, wantOK: true},
		{in: "8.66MB", want: 8_660_000, wantOK: true},
		{in: " 8.66 MB ", want: 8_660_000, wantOK: true},
		{in: "1.54GB", want: 1_540_000_000, wantOK: true},
		{in: "1.2TB", want: 1_200_000_000_000, wantOK: true},
		{in: "0", want: 0, wantOK: true},
		{in: "123456", want: 123_456, wantOK: true},
		{in: "10MiB", want: 10 * 1024 * 1024, wantOK: true},
		{in: "", wantOK: false},
		{in: "   ", wantOK: false},
		{in: "abc", wantOK: false},
		{in: "MB", wantOK: false},
		{in: "-5MB", wantOK: false},
		{in: "-10", wantOK: false},
		{in: "12.34", wantOK: false},
		{in: "NaN", wantOK: false},
		{in: "Inf", wantOK: false},
		{in: "12XB", wantOK: false},
		{in: "12..3MB", wantOK: false},
		{in: "8.66MB extra", wantOK: false},
	}
	for _, tt := range tests {
		got, ok := ParseImageSize(tt.in)
		if ok != tt.wantOK || got != tt.want {
			t.Errorf("ParseImageSize(%q) = (%d, %v), want (%d, %v)", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestListImagesEmptyAndErrors(t *testing.T) {
	t.Run("empty output", func(t *testing.T) {
		rt, _ := newTestRuntime(KindDocker, map[string]fakeResponse{imagesCmdDocker: {out: "\n"}})
		got, err := rt.ListImages(context.Background())
		if err != nil || len(got) != 0 {
			t.Errorf("ListImages() = %v, %v; want empty, nil", got, err)
		}
	})
	t.Run("command failure", func(t *testing.T) {
		rt, _ := newTestRuntime(KindDocker, map[string]fakeResponse{imagesCmdDocker: {err: errors.New("boom")}})
		if _, err := rt.ListImages(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("ListImages() error = %v, want boom", err)
		}
	})
	t.Run("malformed json", func(t *testing.T) {
		rt, _ := newTestRuntime(KindDocker, map[string]fakeResponse{imagesCmdDocker: {out: "{not json"}})
		if _, err := rt.ListImages(context.Background()); err == nil {
			t.Error("ListImages() expected parse error")
		}
	})
}

func TestListContainersDockerNDJSON(t *testing.T) {
	out := `{"ID":"c1","Image":"nextcloud:25.0.13-apache","Names":"nextcloud","State":"running"}
{"ID":"c2","Image":"sha256:aaa","Names":"old,alias","State":"exited"}
`
	rt, _ := newTestRuntime(KindDocker, map[string]fakeResponse{psCmdDocker: {out: out}})

	got, err := rt.ListContainers(context.Background())
	if err != nil {
		t.Fatalf("ListContainers() error: %v", err)
	}
	want := []ContainerInfo{
		{ID: "c1", Name: "nextcloud", Image: "nextcloud:25.0.13-apache", State: "running", Running: true},
		{ID: "c2", Name: "old", Image: "sha256:aaa", ImageID: "sha256:aaa", State: "exited"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListContainers() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestListContainersPodmanArray(t *testing.T) {
	out := `[
 {"Id":"p1","Names":["db"],"Image":"docker.io/library/postgres:15","ImageID":"fff","State":"running"},
 {"Id":"p2","Names":["web"],"Image":"localhost/web:dev","ImageID":"eee","State":"stopped"}
]`
	rt, _ := newTestRuntime(KindPodman, map[string]fakeResponse{psCmdPodman: {out: out}})

	got, err := rt.ListContainers(context.Background())
	if err != nil {
		t.Fatalf("ListContainers() error: %v", err)
	}
	want := []ContainerInfo{
		{ID: "p1", Name: "db", Image: "docker.io/library/postgres:15", ImageID: "fff", State: "running", Running: true},
		{ID: "p2", Name: "web", Image: "localhost/web:dev", ImageID: "eee", State: "stopped"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListContainers() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestContainersForImage(t *testing.T) {
	out := `[
 {"Id":"p1","Names":["byid"],"Image":"something-else:1","ImageID":"aaa","State":"running"},
 {"Id":"p2","Names":["byref"],"Image":"docker.io/library/nextcloud:25.0.13-apache","ImageID":"zzz","State":"running"},
 {"Id":"p3","Names":["other"],"Image":"redis:7","ImageID":"rrr","State":"running"}
]`
	rt, _ := newTestRuntime(KindPodman, map[string]fakeResponse{psCmdPodman: {out: out}})

	img := LocalImage{ID: "sha256:aaa", Reference: "nextcloud:25.0.13-apache"}
	got, err := rt.ContainersForImage(context.Background(), img)
	if err != nil {
		t.Fatalf("ContainersForImage() error: %v", err)
	}
	var names []string
	for _, c := range got {
		names = append(names, c.Name)
	}
	if want := []string{"byid", "byref"}; !reflect.DeepEqual(names, want) {
		t.Errorf("ContainersForImage() names = %v, want %v", names, want)
	}
}

func TestPullImage(t *testing.T) {
	rt, runner := newTestRuntime(KindDocker, map[string]fakeResponse{"docker pull nextcloud:26": {}})
	if err := rt.PullImage(context.Background(), "nextcloud:26"); err != nil {
		t.Fatalf("PullImage() error: %v", err)
	}
	if len(runner.calls) != 1 || runner.calls[0] != "docker pull nextcloud:26" {
		t.Errorf("calls = %v", runner.calls)
	}

	rt, _ = newTestRuntime(KindDocker, map[string]fakeResponse{"docker pull nope:1": {err: errors.New("not found")}})
	if err := rt.PullImage(context.Background(), "nope:1"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("PullImage() error = %v, want not found", err)
	}
}

func TestDeleteImage(t *testing.T) {
	rt, runner := newTestRuntime(KindDocker, map[string]fakeResponse{"docker rmi nextcloud:26": {}})
	if err := rt.DeleteImage(context.Background(), "nextcloud:26"); err != nil {
		t.Fatalf("DeleteImage() error: %v", err)
	}
	if len(runner.calls) != 1 || runner.calls[0] != "docker rmi nextcloud:26" {
		t.Errorf("calls = %v", runner.calls)
	}

	rt, _ = newTestRuntime(KindDocker, map[string]fakeResponse{"docker rmi busy:1": {err: errors.New("image is being used by running container")}})
	if err := rt.DeleteImage(context.Background(), "busy:1"); err == nil || !strings.Contains(err.Error(), "running container") {
		t.Errorf("DeleteImage() error = %v, want running container error", err)
	}

	if err := rt.DeleteImage(context.Background(), "   "); err == nil {
		t.Errorf("DeleteImage(empty) expected error, got nil")
	}
}

const inspectJSON = `[{
 "Id": "0123456789abcdef0123456789abcdef",
 "Name": "/nextcloud",
 "Config": {
  "Hostname": "0123456789ab",
  "User": "www-data",
  "Env": ["TZ=UTC", "MYSQL_HOST=db"],
  "Cmd": ["apache2-foreground"],
  "Entrypoint": ["/entrypoint.sh", "--init"],
  "WorkingDir": "/var/www/html",
  "Labels": {"b": "2", "a": "1"},
  "ExposedPorts": {"80/tcp": {}}
 },
 "HostConfig": {
  "Binds": ["/srv/nc:/var/www/html:rw", "ncdata:/data"],
  "Mounts": [{"Type": "bind", "Source": "/etc/ssl", "Target": "/ssl", "ReadOnly": true}],
  "PortBindings": {"80/tcp": [{"HostIp": "", "HostPort": "8080"}, {"HostIp": "127.0.0.1", "HostPort": "8443"}]},
  "RestartPolicy": {"Name": "on-failure", "MaximumRetryCount": 3},
  "NetworkMode": "appnet",
  "Privileged": true,
  "CapAdd": ["NET_ADMIN"],
  "CapDrop": ["MKNOD"],
  "ExtraHosts": ["host.docker.internal:host-gateway"],
  "Devices": [{"PathOnHost": "/dev/fuse", "PathInContainer": "/dev/fuse", "CgroupPermissions": "rwm"}]
 },
 "NetworkSettings": {"Networks": {
  "appnet": {"Aliases": ["web", "0123456789ab"]},
  "backend": {"Aliases": ["nc"]}
 }}
}]`

var wantCreateArgs = "docker create --name nextcloud" +
	" -e TZ=UTC -e MYSQL_HOST=db" +
	" --workdir /var/www/html --user www-data --label a=1 --label b=2" +
	" --expose 80/tcp -p 8080:80/tcp -p 127.0.0.1:8443:80/tcp" +
	" -v /srv/nc:/var/www/html:rw -v ncdata:/data" +
	" --mount type=bind,source=/etc/ssl,target=/ssl,readonly" +
	" --restart on-failure:3 --privileged --cap-add NET_ADMIN --cap-drop MKNOD" +
	" --add-host host.docker.internal:host-gateway --device /dev/fuse:/dev/fuse:rwm" +
	" --network appnet --network-alias web" +
	" --entrypoint /entrypoint.sh nextcloud:26 --init apache2-foreground"

func recreateResponses() map[string]fakeResponse {
	return map[string]fakeResponse{
		"docker inspect c1": {out: inspectJSON},
		"docker stop c1":    {},
		"docker rename c1 nextcloud-buoy-backup-1700000000": {},
		wantCreateArgs: {},
		"docker network connect --alias nc backend nextcloud":      {},
		"docker start nextcloud":                                   {},
		"docker rm nextcloud-buoy-backup-1700000000":               {},
		"docker rm -f nextcloud":                                   {},
		"docker rename nextcloud-buoy-backup-1700000000 nextcloud": {},
	}
}

var runningContainer = ContainerInfo{ID: "c1", Name: "nextcloud", Image: "nextcloud:25.0.13-apache", State: "running", Running: true}

func TestRecreateContainerSuccess(t *testing.T) {
	rt, runner := newTestRuntime(KindDocker, recreateResponses())

	if err := rt.RecreateContainer(context.Background(), runningContainer, "nextcloud:26"); err != nil {
		t.Fatalf("RecreateContainer() error: %v", err)
	}
	want := []string{
		"docker inspect c1",
		"docker stop c1",
		"docker rename c1 nextcloud-buoy-backup-1700000000",
		wantCreateArgs,
		"docker network connect --alias nc backend nextcloud",
		"docker start nextcloud",
		"docker rm nextcloud-buoy-backup-1700000000",
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(runner.calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestRecreateContainerStoppedIsNotStarted(t *testing.T) {
	rt, runner := newTestRuntime(KindDocker, recreateResponses())
	stopped := runningContainer
	stopped.Running, stopped.State = false, "exited"

	if err := rt.RecreateContainer(context.Background(), stopped, "nextcloud:26"); err != nil {
		t.Fatalf("RecreateContainer() error: %v", err)
	}
	for _, c := range runner.calls {
		if strings.HasPrefix(c, "docker stop") || strings.HasPrefix(c, "docker start") {
			t.Errorf("unexpected call for stopped container: %s", c)
		}
	}
}

func TestRecreateContainerArgsOmitDefaults(t *testing.T) {
	const minimalInspect = `[{
	 "Id": "abc", "Name": "/svc",
	 "Config": {"Hostname": "abc", "Env": ["A=1"], "Cmd": ["run"]},
	 "HostConfig": {"NetworkMode": "default", "RestartPolicy": {"Name": "no"}, "PortBindings": {"53/udp": [{"HostIp": "", "HostPort": ""}]}},
	 "NetworkSettings": {"Networks": {"bridge": {"Aliases": null}}}
	}]`
	rt, runner := newTestRuntime(KindPodman, map[string]fakeResponse{
		"podman inspect c9": {out: minimalInspect},
		"podman stop c9":    {},
		"podman rename c9 svc-buoy-backup-1700000000":         {},
		"podman create --name svc -e A=1 -p 53/udp img:2 run": {},
		"podman rm svc-buoy-backup-1700000000":                {},
	})
	c := ContainerInfo{ID: "c9", Name: "svc", Running: false}
	if err := rt.RecreateContainer(context.Background(), c, "img:2"); err != nil {
		t.Fatalf("RecreateContainer() error: %v (calls: %v)", err, runner.calls)
	}
}

const startNew = "docker start nextcloud"

func TestRecreateContainerRollback(t *testing.T) {
	boom := errors.New("create exploded")

	tests := []struct {
		name      string
		running   bool
		fail      string
		wantCalls []string
	}{
		{
			name:    "create failure restores and restarts running container",
			running: true,
			fail:    wantCreateArgs,
			wantCalls: []string{
				"docker rm -f nextcloud",
				"docker rename nextcloud-buoy-backup-1700000000 nextcloud",
				"docker start nextcloud",
			},
		},
		{
			name:    "start failure removes new container and restarts original",
			running: true,
			fail:    startNew,
			wantCalls: []string{
				"docker rm -f nextcloud",
				"docker rename nextcloud-buoy-backup-1700000000 nextcloud",
				"docker start nextcloud",
			},
		},
		{
			name:    "network connect failure rolls back",
			running: true,
			fail:    "docker network connect --alias nc backend nextcloud",
			wantCalls: []string{
				"docker rm -f nextcloud",
				"docker rename nextcloud-buoy-backup-1700000000 nextcloud",
				"docker start nextcloud",
			},
		},
		{
			name:    "stopped container is renamed back but not restarted",
			running: false,
			fail:    wantCreateArgs,
			wantCalls: []string{
				"docker rm -f nextcloud",
				"docker rename nextcloud-buoy-backup-1700000000 nextcloud",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := recreateResponses()
			if tt.fail != startNew {
				responses[tt.fail] = fakeResponse{err: boom}
			}
			rt, runner := newTestRuntime(KindDocker, responses)
			c := runningContainer
			c.Running = tt.running

			// The rollback restart of the original shares the "docker start nextcloud"
			// command line, so let it succeed on the second invocation.
			if tt.fail == startNew {
				rt.runner = &failFirstRunner{inner: runner, failLine: tt.fail, err: boom}
			}

			err := rt.RecreateContainer(context.Background(), c, "nextcloud:26")
			if !errors.Is(err, boom) {
				t.Fatalf("RecreateContainer() error = %v, want wrapping %v", err, boom)
			}

			idx := -1
			for i, call := range runner.calls {
				if call == tt.fail {
					idx = i
					break
				}
			}
			if idx < 0 {
				t.Fatalf("failing command %q never ran; calls: %v", tt.fail, runner.calls)
			}
			if got := runner.calls[idx+1:]; !reflect.DeepEqual(got, tt.wantCalls) {
				t.Errorf("rollback calls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.wantCalls, "\n"))
			}
			if _, removed := runner.callWithPrefix("docker rm nextcloud-buoy-backup"); removed {
				t.Error("backup must not be removed after a failed recreate")
			}
		})
	}
}

// failFirstRunner fails only the first invocation of failLine.
type failFirstRunner struct {
	inner    *fakeRunner
	failLine string
	err      error
	failed   bool
}

func (f *failFirstRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	if line == f.failLine && !f.failed {
		f.failed = true
		f.inner.calls = append(f.inner.calls, line)
		return nil, f.err
	}
	return f.inner.Run(ctx, name, args...)
}

func TestRecreateContainerStopFailureLeavesContainerUntouched(t *testing.T) {
	responses := recreateResponses()
	responses["docker stop c1"] = fakeResponse{err: errors.New("cannot stop")}
	rt, runner := newTestRuntime(KindDocker, responses)

	if err := rt.RecreateContainer(context.Background(), runningContainer, "nextcloud:26"); err == nil {
		t.Fatal("RecreateContainer() expected error")
	}
	if _, renamed := runner.callWithPrefix("docker rename"); renamed {
		t.Error("container must not be renamed when stop fails")
	}
}

func TestRecreateContainerRenameFailureRestartsOriginal(t *testing.T) {
	responses := recreateResponses()
	responses["docker rename c1 nextcloud-buoy-backup-1700000000"] = fakeResponse{err: errors.New("rename failed")}
	responses["docker start c1"] = fakeResponse{}
	rt, runner := newTestRuntime(KindDocker, responses)

	if err := rt.RecreateContainer(context.Background(), runningContainer, "nextcloud:26"); err == nil {
		t.Fatal("RecreateContainer() expected error")
	}
	if _, started := runner.callWithPrefix("docker start c1"); !started {
		t.Errorf("original container was not restarted; calls: %v", runner.calls)
	}
}

func TestParseDockerPullStream(t *testing.T) {
	stream := strings.Join([]string{
		`{"status":"Pulling from library/nextcloud","id":"26"}`,
		`{"status":"Pulling fs layer","id":"aaa111"}`,
		`{"status":"Pulling fs layer","id":"bbb222"}`,
		`{"status":"Downloading","id":"aaa111","progressDetail":{"current":400,"total":1000}}`,
		`{"status":"Downloading","id":"bbb222","progressDetail":{"current":250,"total":500}}`,
		`{"status":"Verifying Checksum","id":"bbb222"}`,
		`{"status":"Download complete","id":"aaa111"}`,
		`{"status":"Extracting","id":"aaa111","progressDetail":{"current":100,"total":1000}}`,
		`{"status":"Pull complete","id":"aaa111"}`,
		`{"status":"Already exists","id":"ccc333"}`,
		`{"status":"Status: Downloaded newer image for nextcloud:26"}`,
	}, "\n")

	var events []PullProgress
	err := parseDockerPullStream(strings.NewReader(stream), "nextcloud:26", func(p PullProgress) {
		events = append(events, p)
	})
	if err != nil {
		t.Fatalf("parseDockerPullStream() unexpected error: %v", err)
	}

	want := []PullProgress{
		{ImageRef: "nextcloud:26", LayerID: "26", Status: "Pulling from library/nextcloud"},
		{ImageRef: "nextcloud:26", LayerID: "aaa111", Status: "Pulling fs layer", LayersTotal: 1},
		{ImageRef: "nextcloud:26", LayerID: "bbb222", Status: "Pulling fs layer", LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "aaa111", Status: "Downloading", LayerCurrentBytes: 400, LayerTotalBytes: 1000, TotalDownloaded: 400, TotalBytes: 1000, LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "bbb222", Status: "Downloading", LayerCurrentBytes: 250, LayerTotalBytes: 500, TotalDownloaded: 650, TotalBytes: 1500, LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "bbb222", Status: "Verifying Checksum", LayerCurrentBytes: 500, LayerTotalBytes: 500, TotalDownloaded: 900, TotalBytes: 1500, LayersDone: 1, LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "aaa111", Status: "Download complete", LayerCurrentBytes: 1000, LayerTotalBytes: 1000, TotalDownloaded: 1500, TotalBytes: 1500, LayersDone: 2, LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "aaa111", Status: "Extracting", LayerCurrentBytes: 1000, LayerTotalBytes: 1000, TotalDownloaded: 1500, TotalBytes: 1500, LayersDone: 2, LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "aaa111", Status: "Pull complete", LayerCurrentBytes: 1000, LayerTotalBytes: 1000, TotalDownloaded: 1500, TotalBytes: 1500, LayersDone: 2, LayersTotal: 2},
		{ImageRef: "nextcloud:26", LayerID: "ccc333", Status: "Already exists", TotalDownloaded: 1500, TotalBytes: 1500, LayersDone: 3, LayersTotal: 3},
		{ImageRef: "nextcloud:26", Status: "Status: Downloaded newer image for nextcloud:26", TotalDownloaded: 1500, TotalBytes: 1500, LayersDone: 3, LayersTotal: 3},
	}

	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events =\n%+v\nwant\n%+v", events, want)
	}
}

func TestParseDockerPullStreamErrors(t *testing.T) {
	t.Run("error field", func(t *testing.T) {
		stream := `{"status":"Pulling from library/nope","id":"1"}
{"errorDetail":{"message":"manifest unknown"},"error":"manifest for nope:1 not found"}`
		err := parseDockerPullStream(strings.NewReader(stream), "nope:1", nil)
		if err == nil || !strings.Contains(err.Error(), "manifest for nope:1 not found") {
			t.Fatalf("error = %v, want manifest not found", err)
		}
	})

	t.Run("errorDetail message only", func(t *testing.T) {
		stream := `{"errorDetail":{"message":"unauthorized: authentication required"}}`
		err := parseDockerPullStream(strings.NewReader(stream), "priv/img:1", nil)
		if err == nil || !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("error = %v, want unauthorized", err)
		}
	})

	t.Run("invalid json", func(t *testing.T) {
		err := parseDockerPullStream(strings.NewReader("{bad"), "img:1", nil)
		if err == nil {
			t.Fatal("expected decode error")
		}
	})
}

func TestParseCLIPullLineDocker(t *testing.T) {
	var events []PullProgress
	tracker := newPullProgressTracker("nginx:1.27", func(p PullProgress) {
		events = append(events, p)
	})

	lines := []string{
		"1.27: Pulling from library/nginx",
		"abc111: Pulling fs layer",
		"def222: Already exists",
		"abc111: Downloading [=====>                                             ]  1.5MB/3MB",
		"abc111: Download complete",
		"abc111: Extracting [==================================================>]     3MB/3MB",
		"abc111: Pull complete",
		"Digest: sha256:deadbeef",
	}
	for _, line := range lines {
		tracker.parseCLIPullLine(line)
	}

	if len(events) != len(lines) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(lines), events)
	}

	// Downloading 1.5MB/3MB
	dl := events[3]
	if dl.LayerID != "abc111" || dl.Status != "Downloading" {
		t.Errorf("dl = %+v", dl)
	}
	if dl.LayerCurrentBytes != 1_500_000 || dl.LayerTotalBytes != 3_000_000 {
		t.Errorf("dl bytes = %d/%d, want 1500000/3000000", dl.LayerCurrentBytes, dl.LayerTotalBytes)
	}
	if dl.LayersDone != 1 || dl.LayersTotal != 2 {
		t.Errorf("dl layers = %d/%d, want 1/2", dl.LayersDone, dl.LayersTotal)
	}

	// Download complete sets current=total and increments LayersDone
	dc := events[4]
	if dc.LayerCurrentBytes != 3_000_000 || dc.TotalDownloaded != 3_000_000 || dc.LayersDone != 2 || dc.LayersTotal != 2 {
		t.Errorf("download complete = %+v", dc)
	}

	// Final digest event keeps layer totals intact
	last := events[len(events)-1]
	if last.LayersDone != 2 || last.LayersTotal != 2 || last.TotalDownloaded != 3_000_000 || last.TotalBytes != 3_000_000 {
		t.Errorf("last = %+v", last)
	}
}

func TestParseCLIPullLinePodman(t *testing.T) {
	var events []PullProgress
	tracker := newPullProgressTracker("ghcr.io/org/app:v2", func(p PullProgress) {
		events = append(events, p)
	})

	lines := []string{
		"Trying to pull ghcr.io/org/app:v2...",
		"Getting image source signatures",
		"Copying blob aaa111 [--------------------------------------] 0.0b / 10MiB",
		"Copying blob aaa111 1.2 MiB / 10 MiB",
		"Copying blob bbb222 skipped: already exists",
		"Copying blob aaa111 done",
		"Copying config ccc333 done",
	}
	for _, line := range lines {
		tracker.parseCLIPullLine(line)
	}

	if len(events) != 4 {
		t.Fatalf("got %d blob events, want 4: %+v", len(events), events)
	}

	const mib = 1024 * 1024
	if events[1].LayerID != "aaa111" || events[1].LayerCurrentBytes != 1258291 || events[1].LayerTotalBytes != 10*mib {
		t.Errorf("podman progress = %+v", events[1])
	}
	if events[2].LayerID != "bbb222" || events[2].LayersDone != 1 || events[2].LayersTotal != 2 {
		t.Errorf("podman skipped = %+v", events[2])
	}
	doneEv := events[3]
	if doneEv.LayerID != "aaa111" || doneEv.Status != "done" ||
		doneEv.LayerCurrentBytes != 10*mib || doneEv.TotalDownloaded != 10*mib ||
		doneEv.LayersDone != 2 || doneEv.LayersTotal != 2 {
		t.Errorf("podman done = %+v", doneEv)
	}
}

type fakeStreamingRunner struct {
	fakeRunner
	streamLines []string
	streamErr   error
	streamCalls []string
}

func (f *fakeStreamingRunner) Stream(_ context.Context, onLine func(string), name string, args ...string) error {
	line := strings.Join(append([]string{name}, args...), " ")
	f.streamCalls = append(f.streamCalls, line)
	for _, l := range f.streamLines {
		if onLine != nil {
			onLine(l)
		}
	}
	return f.streamErr
}

func TestPullImageWithProgressFakeRunnerFallback(t *testing.T) {
	t.Run("non-streaming runner falls back to Run", func(t *testing.T) {
		rt, runner := newTestRuntime(KindDocker, map[string]fakeResponse{"docker pull alpine:3.20": {}})
		var called bool
		err := rt.PullImageWithProgress(context.Background(), "alpine:3.20", func(PullProgress) {
			called = true
		})
		if err != nil {
			t.Fatalf("PullImageWithProgress() error: %v", err)
		}
		if called {
			t.Error("expected no progress callbacks from plain fakeRunner")
		}
		if len(runner.calls) != 1 || runner.calls[0] != "docker pull alpine:3.20" {
			t.Errorf("calls = %v", runner.calls)
		}
	})

	t.Run("nil callback uses Run even when StreamingRunner is available", func(t *testing.T) {
		sr := &fakeStreamingRunner{
			fakeRunner: fakeRunner{responses: map[string]fakeResponse{"podman pull alpine:3.20": {}}},
			streamLines: []string{
				"Copying blob a1 done",
			},
		}
		rt := newCLIRuntime(KindPodman, sr)
		if err := rt.PullImageWithProgress(context.Background(), "alpine:3.20", nil); err != nil {
			t.Fatalf("PullImageWithProgress() error: %v", err)
		}
		if len(sr.calls) != 1 || len(sr.streamCalls) != 0 {
			t.Errorf("expected Run only; run=%v stream=%v", sr.calls, sr.streamCalls)
		}
	})
}

func TestPullImageWithProgressDockerSocketAndFallbacks(t *testing.T) {
	t.Run("dockerPullStream succeeds", func(t *testing.T) {
		sr := &fakeStreamingRunner{}
		rt := newCLIRuntime(KindDocker, sr)
		rt.dockerPullStream = func(_ context.Context, ref string) (io.ReadCloser, error) {
			if ref != "redis:7" {
				t.Errorf("ref = %q, want redis:7", ref)
			}
			ndjson := `{"status":"Pulling fs layer","id":"l1"}
{"status":"Downloading","id":"l1","progressDetail":{"current":100,"total":200}}
{"status":"Pull complete","id":"l1"}
`
			return io.NopCloser(strings.NewReader(ndjson)), nil
		}

		var got []PullProgress
		if err := rt.PullImageWithProgress(context.Background(), "redis:7", func(p PullProgress) {
			got = append(got, p)
		}); err != nil {
			t.Fatalf("PullImageWithProgress() error: %v", err)
		}
		if len(sr.streamCalls) != 0 {
			t.Errorf("expected socket path without CLI fallback, got streamCalls=%v", sr.streamCalls)
		}
		if len(got) != 3 || got[2].LayersDone != 1 || got[2].TotalDownloaded != 200 {
			t.Errorf("progress = %+v", got)
		}
	})

	t.Run("dockerPullStream error before streaming falls back to CLI StreamingRunner", func(t *testing.T) {
		sr := &fakeStreamingRunner{
			streamLines: []string{
				"l1: Pulling fs layer",
				"l1: Pull complete",
			},
		}
		rt := newCLIRuntime(KindDocker, sr)
		rt.dockerPullStream = func(context.Context, string) (io.ReadCloser, error) {
			return nil, errors.New("status 401")
		}

		var got []PullProgress
		if err := rt.PullImageWithProgress(context.Background(), "ghcr.io/org/priv:1", func(p PullProgress) {
			got = append(got, p)
		}); err != nil {
			t.Fatalf("PullImageWithProgress() error: %v", err)
		}
		if len(sr.streamCalls) != 1 || sr.streamCalls[0] != "docker pull ghcr.io/org/priv:1" {
			t.Errorf("streamCalls = %v", sr.streamCalls)
		}
		if len(got) != 2 || got[1].LayersDone != 1 {
			t.Errorf("progress = %+v", got)
		}
	})

	t.Run("podman uses StreamingRunner", func(t *testing.T) {
		sr := &fakeStreamingRunner{
			streamLines: []string{
				"Copying blob b1 512 B / 1024 B",
				"Copying blob b1 done",
			},
		}
		rt := newCLIRuntime(KindPodman, sr)

		var got []PullProgress
		if err := rt.PullImageWithProgress(context.Background(), "alpine:3.20", func(p PullProgress) {
			got = append(got, p)
		}); err != nil {
			t.Fatalf("PullImageWithProgress() error: %v", err)
		}
		if len(sr.streamCalls) != 1 || sr.streamCalls[0] != "podman pull alpine:3.20" {
			t.Errorf("streamCalls = %v", sr.streamCalls)
		}
		if len(got) != 2 || got[1].TotalDownloaded != 1024 || got[1].LayersDone != 1 {
			t.Errorf("progress = %+v", got)
		}
	})
}

func TestOpenDockerPullStreamUnixSocketAndAuth(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "docker-cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{"auths":{"ghcr.io":{"username":"alice","password":"secret","auth":"YWxpY2U6c2VjcmV0"}}}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", cfgDir)

	sockDir, err := os.MkdirTemp("/tmp", "buoy-sock-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "docker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix://"+sockPath)

	var gotMethod, gotPath, gotQuery, gotAuth string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotAuth = r.Header.Get("X-Registry-Auth")
			if r.URL.Query().Get("fromImage") == "ghcr.io/org/forbidden" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintln(w, `{"status":"Pull complete","id":"layer1"}`)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	rc, err := openDockerPullStream(context.Background(), "ghcr.io/org/app:v1")
	if err != nil {
		t.Fatalf("openDockerPullStream() error: %v", err)
	}
	defer rc.Close()

	if gotMethod != http.MethodPost || gotPath != "/images/create" {
		t.Errorf("request = %s %s, want POST /images/create", gotMethod, gotPath)
	}
	if !strings.Contains(gotQuery, "fromImage=ghcr.io%2Forg%2Fapp") || !strings.Contains(gotQuery, "tag=v1") {
		t.Errorf("query = %q", gotQuery)
	}
	decodedAuth, err := base64.URLEncoding.DecodeString(gotAuth)
	if err != nil {
		t.Fatalf("decode X-Registry-Auth %q: %v", gotAuth, err)
	}
	var authObj map[string]string
	if err := json.Unmarshal(decodedAuth, &authObj); err != nil {
		t.Fatalf("unmarshal X-Registry-Auth: %v", err)
	}
	if authObj["username"] != "alice" || authObj["password"] != "secret" || authObj["serveraddress"] != "ghcr.io" {
		t.Errorf("authObj = %+v", authObj)
	}

	var events []PullProgress
	if err := parseDockerPullStream(rc, "ghcr.io/org/app:v1", func(p PullProgress) {
		events = append(events, p)
	}); err != nil {
		t.Fatalf("parseDockerPullStream() error: %v", err)
	}
	if len(events) != 1 || events[0].LayersDone != 1 {
		t.Errorf("events = %+v", events)
	}

	// 401 returns error before streaming so caller can fall back to CLI.
	if _, err := openDockerPullStream(context.Background(), "ghcr.io/org/forbidden:1"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("expected 401 error, got %v", err)
	}
}
