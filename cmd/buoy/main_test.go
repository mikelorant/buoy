package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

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
	results := []registry.CheckResult{
		{
			Reference:    "nextcloud:25.0.13-apache",
			CurrentTag:   "25.0.13-apache",
			LatestTag:    "31.0.0-apache",
			NewReference: "nextcloud:31.0.0-apache",
			Kind:         semver.UpdateMajor,
		},
		{
			Reference:  "redis:7.2.4",
			CurrentTag: "7.2.4",
			LatestTag:  "7.2.4",
			Kind:       semver.UpdateNone,
		},
	}

	deps := cliDeps{
		detectRuntime: func(_ context.Context, _ runtime.RuntimeKind) (runtime.Runtime, error) {
			return &stubRuntime{
				kind: runtime.KindDocker,
				images: []runtime.LocalImage{
					{Reference: "nextcloud:25.0.13-apache"},
					{Reference: "redis:7.2.4"},
				},
			}, nil
		},
		newChecker: func() tui.ImageChecker {
			return &stubChecker{results: results}
		},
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
	for _, want := range []string{"IMAGE", "CURRENT", "LATEST", "STATUS", "nextcloud", "31.0.0-apache", "Major", "redis", "Up to date"} {
		if !strings.Contains(tableOut, want) {
			t.Errorf("check table output missing %q:\n%s", want, tableOut)
		}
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
	if decoded.Results[0].Kind != "major" || !decoded.Results[0].Updatable || decoded.Results[0].NewReference != "nextcloud:31.0.0-apache" {
		t.Errorf("unexpected first JSON result: %+v", decoded.Results[0])
	}
	if decoded.Results[1].Kind != "none" || decoded.Results[1].Updatable {
		t.Errorf("unexpected second JSON result: %+v", decoded.Results[1])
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
