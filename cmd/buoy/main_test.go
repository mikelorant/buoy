package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
	"github.com/mikelorant/buoy/internal/semver"
	"github.com/mikelorant/buoy/internal/tui"
)

type stubRuntime struct {
	kind   runtime.RuntimeKind
	images []runtime.LocalImage
	err    error
}

func (s *stubRuntime) Kind() runtime.RuntimeKind                               { return s.kind }
func (s *stubRuntime) ListImages(context.Context) ([]runtime.LocalImage, error) { return s.images, s.err }
func (s *stubRuntime) ListContainers(context.Context) ([]runtime.ContainerInfo, error) {
	return nil, nil
}
func (s *stubRuntime) ContainersForImage(context.Context, runtime.LocalImage) ([]runtime.ContainerInfo, error) {
	return nil, nil
}
func (s *stubRuntime) PullImage(context.Context, string) error { return nil }
func (s *stubRuntime) PullImageWithProgress(ctx context.Context, ref string, _ func(runtime.PullProgress)) error {
	return s.PullImage(ctx, ref)
}
func (s *stubRuntime) DeleteImage(context.Context, string) error { return nil }
func (s *stubRuntime) RecreateContainer(context.Context, runtime.ContainerInfo, string) error {
	return nil
}

type stubChecker struct {
	results []registry.CheckResult
}

func (s *stubChecker) CheckAll(_ context.Context, _ []registry.ImageInput, _ int, _ func(registry.CheckResult)) []registry.CheckResult {
	return s.results
}

func TestNewRootCmdFlags(t *testing.T) {
	cmd := newRootCmd()

	if cmd.Use != "buoy" {
		t.Errorf("Use = %q, want %q", cmd.Use, "buoy")
	}
	if cmd.Short == "" {
		t.Error("Short description is empty")
	}

	pf := cmd.PersistentFlags()
	if got, err := pf.GetString("runtime"); err != nil || got != "auto" {
		t.Errorf("--runtime default = (%q, %v), want (%q, nil)", got, err, "auto")
	}
	if got, err := pf.GetBool("icons"); err != nil || !got {
		t.Errorf("--icons default = (%v, %v), want (true, nil)", got, err)
	}
	if got, err := pf.GetInt("concurrency"); err != nil || got != 6 {
		t.Errorf("--concurrency default = (%d, %v), want (6, nil)", got, err)
	}

	checkCmd, _, err := cmd.Find([]string{"check"})
	if err != nil || checkCmd == nil || checkCmd.Name() != "check" {
		t.Fatalf("expected check subcommand, got (%v, %v)", checkCmd, err)
	}
	if got, err := checkCmd.Flags().GetBool("json"); err != nil || got {
		t.Errorf("check --json default = (%v, %v), want (false, nil)", got, err)
	}
}

func TestRootCmdRunsTUI(t *testing.T) {
	var gotPreferred runtime.RuntimeKind
	var gotOpts tui.Options
	tuiCalled := false

	deps := cliDeps{
		detectRuntime: func(_ context.Context, preferred runtime.RuntimeKind) (runtime.Runtime, error) {
			gotPreferred = preferred
			return &stubRuntime{kind: runtime.KindPodman}, nil
		},
		newChecker: func() tui.ImageChecker {
			return &stubChecker{}
		},
		runTUI: func(_ context.Context, opts tui.Options) error {
			tuiCalled = true
			gotOpts = opts
			return nil
		},
	}

	cmd := newRootCmdWithDeps(deps)
	cmd.SetArgs([]string{"--runtime", "podman", "--icons=false", "--concurrency", "4"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if !tuiCalled {
		t.Fatal("expected runTUI to be called")
	}
	if gotPreferred != runtime.KindPodman {
		t.Errorf("preferred runtime = %q, want %q", gotPreferred, runtime.KindPodman)
	}
	if gotOpts.Icons {
		t.Errorf("opts.Icons = true, want false")
	}
	if gotOpts.Concurrency != 4 {
		t.Errorf("opts.Concurrency = %d, want 4", gotOpts.Concurrency)
	}
}

func TestCheckSubcommandTableAndJSON(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	ncCreated := now.Add(-3 * 24 * time.Hour).Format(time.RFC3339)
	redisCreated := now.Add(-45 * time.Minute).Format(time.RFC3339)

	results := []registry.CheckResult{
		{
			Reference:  "redis:7.2.4",
			CurrentTag: "7.2.4",
			LatestTag:  "7.2.4",
			Kind:       semver.UpdateNone,
		},
		{
			Reference:    "nextcloud:25.0.13-apache",
			CurrentTag:   "25.0.13-apache",
			LatestTag:    "31.0.0-apache",
			NewReference: "nextcloud:31.0.0-apache",
			Kind:         semver.UpdateMajor,
		},
	}

	deps := cliDeps{
		detectRuntime: func(_ context.Context, _ runtime.RuntimeKind) (runtime.Runtime, error) {
			return &stubRuntime{
				kind: runtime.KindDocker,
				images: []runtime.LocalImage{
					{Reference: "redis:7.2.4", Tag: "7.2.4", Size: "130MB", Created: redisCreated},
					{Reference: "nextcloud:25.0.13-apache", Tag: "25.0.13-apache", Size: "1.1GB", Created: ncCreated},
				},
			}, nil
		},
		newChecker: func() tui.ImageChecker {
			return &stubChecker{results: results}
		},
		now: func() time.Time { return now },
	}

	// Table output
	var tableBuf bytes.Buffer
	cmd := newRootCmdWithDeps(deps)
	cmd.SetOut(&tableBuf)
	cmd.SetArgs([]string{"check", "--icons=false"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check Execute() error = %v", err)
	}
	tableOut := tableBuf.String()
	for _, want := range []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS", "nextcloud", "31.0.0-apache", "1.1GB", "3 days ago", "Major", "redis", "130MB", "45 minutes ago", "Up to date", "2 images · 1.23GB on disk"} {
		if !strings.Contains(tableOut, want) {
			t.Errorf("check table output missing %q:\n%s", want, tableOut)
		}
	}
	wantCols := []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS"}
	ansiRe := regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	var headerCols []string
	for _, line := range strings.Split(ansiRe.ReplaceAllString(tableOut, ""), "\n") {
		if !strings.HasPrefix(line, "│") || !strings.HasSuffix(line, "│") {
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(line, "│"), "│")
		for _, cell := range strings.Split(trimmed, "│") {
			headerCols = append(headerCols, strings.TrimSpace(cell))
		}
		break
	}
	if !reflect.DeepEqual(headerCols, wantCols) {
		t.Errorf("check table header columns = %v, want %v\n%s", headerCols, wantCols, tableOut)
	}
	if strings.Index(tableOut, "nextcloud") > strings.Index(tableOut, "redis") {
		t.Errorf("expected nextcloud before redis in naturally sorted table:\n%s", tableOut)
	}

	// JSON output
	var jsonBuf bytes.Buffer
	cmdJSON := newRootCmdWithDeps(deps)
	cmdJSON.SetOut(&jsonBuf)
	cmdJSON.SetArgs([]string{"check", "--json"})
	if err := cmdJSON.Execute(); err != nil {
		t.Fatalf("check --json Execute() error = %v", err)
	}

	var decoded jsonCheckOutput
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, jsonBuf.String())
	}
	if decoded.Runtime != "docker" {
		t.Errorf("decoded.Runtime = %q, want %q", decoded.Runtime, "docker")
	}
	if len(decoded.Results) != 2 {
		t.Fatalf("len(decoded.Results) = %d, want 2", len(decoded.Results))
	}
	// Naturally sorted: nextcloud first, redis second.
	if decoded.Results[0].Reference != "nextcloud:25.0.13-apache" ||
		decoded.Results[0].Kind != "major" ||
		!decoded.Results[0].Updatable ||
		decoded.Results[0].NewReference != "nextcloud:31.0.0-apache" ||
		decoded.Results[0].Size != "1.1GB" ||
		decoded.Results[0].Created != ncCreated ||
		decoded.Results[0].Age != "3 days ago" {
		t.Errorf("unexpected first JSON result: %+v", decoded.Results[0])
	}
	if decoded.Results[1].Reference != "redis:7.2.4" ||
		decoded.Results[1].Kind != "none" ||
		decoded.Results[1].Updatable ||
		decoded.Results[1].Size != "130MB" ||
		decoded.Results[1].Created != redisCreated ||
		decoded.Results[1].Age != "45 minutes ago" {
		t.Errorf("unexpected second JSON result: %+v", decoded.Results[1])
	}
}

func TestCheckSubcommandNaturalSorting(t *testing.T) {
	deps := cliDeps{
		detectRuntime: func(_ context.Context, _ runtime.RuntimeKind) (runtime.Runtime, error) {
			return &stubRuntime{
				kind: runtime.KindDocker,
				images: []runtime.LocalImage{
					{Reference: "img10:latest", Tag: "latest"},
					{Reference: "app:10", Tag: "10"},
					{Reference: "img2:latest", Tag: "latest"},
					{Reference: "app:2", Tag: "2"},
				},
			}, nil
		},
		newChecker: func() tui.ImageChecker {
			return &stubChecker{
				results: []registry.CheckResult{
					{Reference: "img10:latest", CurrentTag: "latest", Kind: semver.UpdateNone},
					{Reference: "app:10", CurrentTag: "10", Kind: semver.UpdateNone},
					{Reference: "img2:latest", CurrentTag: "latest", Kind: semver.UpdateNone},
					{Reference: "app:2", CurrentTag: "2", Kind: semver.UpdateNone},
				},
			}
		},
	}

	var jsonBuf bytes.Buffer
	cmd := newRootCmdWithDeps(deps)
	cmd.SetOut(&jsonBuf)
	cmd.SetArgs([]string{"check", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check --json Execute() error = %v", err)
	}

	var decoded jsonCheckOutput
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid JSON output: %v", err)
	}
	want := []string{"app:2", "app:10", "img2:latest", "img10:latest"}
	if len(decoded.Results) != len(want) {
		t.Fatalf("len(Results) = %d, want %d", len(decoded.Results), len(want))
	}
	for i, w := range want {
		if decoded.Results[i].Reference != w {
			t.Errorf("Results[%d].Reference = %q, want %q", i, decoded.Results[i].Reference, w)
		}
	}
}

func TestCheckSubcommandErrors(t *testing.T) {
	deps := cliDeps{
		detectRuntime: func(context.Context, runtime.RuntimeKind) (runtime.Runtime, error) {
			return nil, errors.New("no runtime")
		},
	}

	cmd := newRootCmdWithDeps(deps)
	cmd.SetArgs([]string{"check"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "no runtime") {
		t.Fatalf("expected runtime error, got %v", err)
	}

	cmdBadConcurrency := newRootCmdWithDeps(deps)
	cmdBadConcurrency.SetArgs([]string{"check", "--concurrency", "0"})
	if err := cmdBadConcurrency.Execute(); err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("expected concurrency error, got %v", err)
	}
}

func TestCheckSubcommandSharedHashesAndTotals(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	deps := cliDeps{
		detectRuntime: func(_ context.Context, _ runtime.RuntimeKind) (runtime.Runtime, error) {
			return &stubRuntime{
				kind: runtime.KindDocker,
				images: []runtime.LocalImage{
					{ID: "sha256:a1b2c3d0000", Reference: "api:dev", Tag: "dev", Size: "245MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "sha256:a1b2c3d0000", Reference: "org/api:v2", Tag: "v2", Size: "245MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "sha256:3f2c1a00000", Reference: "alpine:3.20", Tag: "3.20", Size: "7.8MB", Created: now.Add(-21 * 24 * time.Hour).Format(time.RFC3339)},
				},
			}, nil
		},
		newChecker: func() tui.ImageChecker {
			return &stubChecker{
				results: []registry.CheckResult{
					{Reference: "api:dev", CurrentTag: "dev", LatestTag: "dev", RemoteDigest: "sha256:c8f40120000", NewReference: "api:dev", Kind: semver.UpdateDigest},
					{Reference: "org/api:v2", CurrentTag: "v2", LatestTag: "v2", Kind: semver.UpdateNone},
					{Reference: "alpine:3.20", CurrentTag: "3.20", LatestTag: "3.21", NewReference: "alpine:3.21", Kind: semver.UpdateMinor},
				},
			}
		},
		now: func() time.Time { return now },
	}

	var buf bytes.Buffer
	cmd := newRootCmdWithDeps(deps)
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"check", "--icons=false"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check Execute() error = %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"TAG",
		"@c8f4012",
		"245MB",
		"╮",
		"╯",
		"3 images (2 unique) · 253MB on disk (245MB shared across 1 image IDs)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("check output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "*") {
		t.Errorf("check output unexpectedly contains '*':\n%s", out)
	}
}

func TestCheckSubcommandRegistryGlyphsAndTruncation(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	longGHCR := "ghcr.io/very-long-organization/very-long-repository-service-name-here:1.0.0"
	ecrRef := "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:2.0.0"
	dockerRef := "docker.io/library/redis:7.2.4"
	localRef := "my-local-dev:latest"

	deps := cliDeps{
		detectRuntime: func(_ context.Context, _ runtime.RuntimeKind) (runtime.Runtime, error) {
			return &stubRuntime{
				kind: runtime.KindDocker,
				images: []runtime.LocalImage{
					{Reference: longGHCR, Tag: "1.0.0", Size: "50MB", RepoDigests: []string{longGHCR + "@sha256:111"}},
					{Reference: ecrRef, Tag: "2.0.0", Size: "80MB", RepoDigests: []string{ecrRef + "@sha256:222"}},
					{Reference: dockerRef, Tag: "7.2.4", Size: "130MB", RepoDigests: []string{dockerRef + "@sha256:333"}},
					{Reference: localRef, Tag: "latest", Size: "20MB", RepoDigests: nil},
				},
			}, nil
		},
		newChecker: func() tui.ImageChecker {
			return &stubChecker{
				results: []registry.CheckResult{
					{Reference: longGHCR, CurrentTag: "1.0.0", LatestTag: "1.0.0", Kind: semver.UpdateNone},
					{Reference: ecrRef, CurrentTag: "2.0.0", LatestTag: "2.1.0", NewReference: "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:2.1.0", Kind: semver.UpdateMinor},
					{Reference: dockerRef, CurrentTag: "7.2.4", LatestTag: "7.2.4", Kind: semver.UpdateNone},
					{Reference: localRef, CurrentTag: "latest", Kind: semver.UpdateSkipped},
				},
			}
		},
		now: func() time.Time { return now },
	}

	var buf bytes.Buffer
	cmd := newRootCmdWithDeps(deps)
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("check Execute() error = %v", err)
	}
	out := buf.String()
	ansiRe := regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	plainOut := ansiRe.ReplaceAllString(out, "")

	for _, want := range []string{
		"\uf270 team/svc",
		"\U000f0868 redis",
		"\U000f07c0 my-local-dev",
		"\U000f02a4 very-long-organization/",
		"…",
	} {
		if !strings.Contains(plainOut, want) {
			t.Errorf("check output missing %q:\n%s", want, plainOut)
		}
	}
	if strings.Contains(plainOut, "123456789012.dkr.ecr") || strings.Contains(plainOut, "docker.io/library/") {
		t.Errorf("check output did not shorten registry hosts:\n%s", plainOut)
	}
	if strings.Contains(plainOut, "Skipped") {
		t.Errorf("check output unexpectedly rendered Skipped status:\n%s", plainOut)
	}

	// Ensure every image stays on a single data row (4 data rows + 1 header row = 5 '│'-bordered lines).
	rowLines := 0
	for _, line := range strings.Split(plainOut, "\n") {
		if strings.HasPrefix(line, "│") && strings.HasSuffix(line, "│") {
			rowLines++
		}
	}
	if rowLines != 5 {
		t.Errorf("got %d table content lines, want 5 (1 header + 4 single-line rows)\n%s", rowLines, out)
	}
}
