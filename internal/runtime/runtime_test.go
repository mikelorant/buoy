package runtime

import (
	"context"
	"errors"
	"os/exec"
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
			Created: "2023-02-01T00:00:00Z", Size: "1.2GB",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListImages() =\n%+v\nwant\n%+v", got, want)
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
		{raw: "0", want: "0B"},
		{raw: "512", want: "512B"},
		{raw: "1500", want: "2kB"},
		{raw: "123456789", want: "123MB"},
		{raw: "1234567890", want: "1.2GB"},
		{raw: "1500000000000", want: "1.5TB"},
	}
	for _, tt := range tests {
		if got := formatImageSize(tt.raw); got != tt.want {
			t.Errorf("formatImageSize(%q) = %q, want %q", tt.raw, got, tt.want)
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
