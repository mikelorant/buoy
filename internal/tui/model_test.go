package tui

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
	"github.com/mikelorant/buoy/internal/semver"
)

type fakeRuntime struct {
	kind           runtime.RuntimeKind
	images         []runtime.LocalImage
	listFn         func(ctx context.Context) ([]runtime.LocalImage, error)
	pullFn         func(ctx context.Context, ref string) error
	pullProgressFn func(ctx context.Context, ref string, onProgress func(runtime.PullProgress)) error
	deleteFn       func(ctx context.Context, ref string) error

	mu      sync.Mutex
	pulled  []string
	deleted []string
}

func (f *fakeRuntime) Kind() runtime.RuntimeKind {
	if f.kind == "" {
		return runtime.KindDocker
	}
	return f.kind
}

func (f *fakeRuntime) ListImages(ctx context.Context) ([]runtime.LocalImage, error) {
	if f.listFn != nil {
		return f.listFn(ctx)
	}
	return f.images, nil
}

func (f *fakeRuntime) ListContainers(context.Context) ([]runtime.ContainerInfo, error) {
	return nil, nil
}

func (f *fakeRuntime) ContainersForImage(context.Context, runtime.LocalImage) ([]runtime.ContainerInfo, error) {
	return nil, nil
}

func (f *fakeRuntime) PullImage(ctx context.Context, ref string) error {
	f.mu.Lock()
	f.pulled = append(f.pulled, ref)
	f.mu.Unlock()
	if f.pullFn != nil {
		return f.pullFn(ctx, ref)
	}
	return nil
}

func (f *fakeRuntime) PullImageWithProgress(ctx context.Context, ref string, onProgress func(runtime.PullProgress)) error {
	f.mu.Lock()
	f.pulled = append(f.pulled, ref)
	f.mu.Unlock()
	if f.pullProgressFn != nil {
		return f.pullProgressFn(ctx, ref, onProgress)
	}
	if f.pullFn != nil {
		return f.pullFn(ctx, ref)
	}
	return nil
}

func (f *fakeRuntime) RecreateContainer(context.Context, runtime.ContainerInfo, string) error {
	return nil
}

func (f *fakeRuntime) DeleteImage(ctx context.Context, ref string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, ref)
	f.mu.Unlock()
	if f.deleteFn != nil {
		return f.deleteFn(ctx, ref)
	}
	return nil
}

func (f *fakeRuntime) DeletedRefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.deleted))
	copy(out, f.deleted)
	return out
}

func (f *fakeRuntime) PulledRefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.pulled))
	copy(out, f.pulled)
	return out
}

type fakeChecker struct {
	results []registry.CheckResult

	mu     sync.Mutex
	calls  int
	inputs [][]registry.ImageInput
}

func (f *fakeChecker) CheckAll(_ context.Context, inputs []registry.ImageInput, _ int, onResult func(registry.CheckResult)) []registry.CheckResult {
	copied := append([]registry.ImageInput(nil), inputs...)
	f.mu.Lock()
	f.calls++
	f.inputs = append(f.inputs, copied)
	f.mu.Unlock()

	for _, res := range f.results {
		if onResult != nil {
			onResult(res)
		}
	}
	return f.results
}

func (f *fakeChecker) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeChecker) LastInputs() []registry.ImageInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inputs) == 0 {
		return nil
	}
	return append([]registry.ImageInput(nil), f.inputs[len(f.inputs)-1]...)
}

func keyRune(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

func keySpecial(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code}
}

func drainCmd(m Model, cmd tea.Cmd) (Model, []tea.Msg) {
	var seen []tea.Msg
	queue := []tea.Cmd{cmd}
	for len(queue) > 0 {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		msg := c()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		seen = append(seen, msg)
		var next tea.Model
		var nextCmd tea.Cmd
		next, nextCmd = m.Update(msg)
		m = next.(Model)
		if nextCmd != nil {
			// Stop re-enqueuing spinner/progress ticks infinitely.
			switch msg.(type) {
			case scanImagesMsg, scanStreamMsg, scanProgressMsg, pullStreamMsg, pullProgressMsg, pullResultMsg:
				queue = append(queue, nextCmd)
			}
		}
	}
	return m, seen
}

func TestNaturalCompareAndSort(t *testing.T) {
	cases := []struct {
		a, b string
		want int // -1, 0, +1
	}{
		{"app:2", "app:10", -1},
		{"node:8-alpine", "node:18-alpine", -1},
		{"v1.2.0", "v1.10.0", -1},
		{"img2", "img10", -1},
		{"App2", "app10", -1},
		{"App:1", "app:1", -1},
		{"img99999999999999999999999999999", "img100000000000000000000000000000", -1},
		{"v02", "v2", -1},
		{"same", "same", 0},
		{"z10", "z2", 1},
	}

	for _, tc := range cases {
		got := NaturalCompare(tc.a, tc.b)
		if got != tc.want {
			t.Errorf("NaturalCompare(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if rev := NaturalCompare(tc.b, tc.a); rev != -tc.want {
			t.Errorf("NaturalCompare(%q, %q) = %d, want %d", tc.b, tc.a, rev, -tc.want)
		}
	}

	images := []runtime.LocalImage{
		{Reference: "img10:latest", Tag: "latest"},
		{Reference: "app:10", Tag: "10"},
		{Reference: "node:18-alpine", Tag: "18-alpine"},
		{Reference: "img2:latest", Tag: "latest"},
		{Reference: "app:2", Tag: "2"},
		{Reference: "node:8-alpine", Tag: "8-alpine"},
		{Reference: "app:v1.10.0", Tag: "v1.10.0"},
		{Reference: "app:v1.2.0", Tag: "v1.2.0"},
	}
	SortImages(images)

	var gotRefs []string
	for _, img := range images {
		gotRefs = append(gotRefs, img.Reference)
	}
	wantRefs := []string{
		"app:2",
		"app:10",
		"app:v1.2.0",
		"app:v1.10.0",
		"img2:latest",
		"img10:latest",
		"node:8-alpine",
		"node:18-alpine",
	}
	if !reflect.DeepEqual(gotRefs, wantRefs) {
		t.Errorf("SortImages = %v, want %v", gotRefs, wantRefs)
	}

	results := []registry.CheckResult{
		{Reference: "app:10", CurrentTag: "10"},
		{Reference: "img10:latest", CurrentTag: "latest"},
		{Reference: "app:2", CurrentTag: "2"},
		{Reference: "img2:latest", CurrentTag: "latest"},
	}
	SortResults(results)
	var gotResRefs []string
	for _, r := range results {
		gotResRefs = append(gotResRefs, r.Reference)
	}
	wantResRefs := []string{"app:2", "app:10", "img2:latest", "img10:latest"}
	if !reflect.DeepEqual(gotResRefs, wantResRefs) {
		t.Errorf("SortResults = %v, want %v", gotResRefs, wantResRefs)
	}
}

func TestSortStripsLocalhostPrefix(t *testing.T) {
	unsortedRefs := []string{
		"localhost/uppy:latest",
		"ghcr.io/org/app10:1.0",
		"coredns:latest",
		"localhost/buoy:latest",
		"localhost:5000/my-app:dev",
		"mikefarah/yq:latest",
		"alpine:latest",
		"localhost/shellshot:latest",
		"123456789012.dkr.ecr.us-east-1.amazonaws.com/svc:1.0",
		"busybox:latest",
		"ghcr.io/org/app2:1.0",
		"localhost/committed:latest",
	}
	wantRefs := []string{
		"123456789012.dkr.ecr.us-east-1.amazonaws.com/svc:1.0",
		"alpine:latest",
		"localhost/buoy:latest",
		"busybox:latest",
		"localhost/committed:latest",
		"coredns:latest",
		"ghcr.io/org/app2:1.0",
		"ghcr.io/org/app10:1.0",
		"localhost:5000/my-app:dev",
		"mikefarah/yq:latest",
		"localhost/shellshot:latest",
		"localhost/uppy:latest",
	}

	tagForRef := func(ref string) string {
		if _, tag, ok := strings.Cut(ref[strings.LastIndex(ref, "/")+1:], ":"); ok {
			return tag
		}
		return ""
	}

	t.Run("SortImages", func(t *testing.T) {
		images := make([]runtime.LocalImage, 0, len(unsortedRefs))
		for _, ref := range unsortedRefs {
			images = append(images, runtime.LocalImage{Reference: ref, Tag: tagForRef(ref)})
		}
		SortImages(images)

		gotRefs := make([]string, len(images))
		for i, img := range images {
			gotRefs[i] = img.Reference
		}
		if !reflect.DeepEqual(gotRefs, wantRefs) {
			t.Errorf("SortImages = %v, want %v", gotRefs, wantRefs)
		}
	})

	t.Run("SortResults", func(t *testing.T) {
		results := make([]registry.CheckResult, 0, len(unsortedRefs))
		for _, ref := range unsortedRefs {
			results = append(results, registry.CheckResult{Reference: ref, CurrentTag: tagForRef(ref)})
		}
		SortResults(results)

		gotRefs := make([]string, len(results))
		for i, res := range results {
			gotRefs[i] = res.Reference
		}
		if !reflect.DeepEqual(gotRefs, wantRefs) {
			t.Errorf("SortResults = %v, want %v", gotRefs, wantRefs)
		}
	})

	t.Run("SortEntries", func(t *testing.T) {
		entries := make([]CheckEntry, 0, len(unsortedRefs))
		for _, ref := range unsortedRefs {
			tag := tagForRef(ref)
			entries = append(entries, CheckEntry{
				Image:  runtime.LocalImage{Reference: ref, Tag: tag},
				Result: registry.CheckResult{Reference: ref, CurrentTag: tag},
			})
		}
		SortEntries(entries)

		gotRefs := make([]string, len(entries))
		for i, entry := range entries {
			gotRefs[i] = entry.Image.Reference
		}
		if !reflect.DeepEqual(gotRefs, wantRefs) {
			t.Errorf("SortEntries = %v, want %v", gotRefs, wantRefs)
		}
	})
}

func TestFormatSize(t *testing.T) {
	if got := FormatSize("512MB"); got != "512MB" {
		t.Errorf("FormatSize(512MB) = %q, want %q", got, "512MB")
	}
	if got := FormatSize("  1.2GB "); got != "1.2GB" {
		t.Errorf("FormatSize(trimmed) = %q, want %q", got, "1.2GB")
	}
	if got := FormatSize(""); got != "-" {
		t.Errorf("FormatSize(\"\") = %q, want %q", got, "-")
	}
	if got := FormatSize("   "); got != "-" {
		t.Errorf("FormatSize(spaces) = %q, want %q", got, "-")
	}
}

func TestFormatAge(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		created string
		want    string
	}{
		{"empty", "", "-"},
		{"invalid", "not-a-timestamp", "-"},
		{"just now 0s", now.Format(time.RFC3339), "just now"},
		{"just now 45s", now.Add(-45 * time.Second).Format(time.RFC3339), "just now"},
		{"1 minute", now.Add(-1 * time.Minute).Format(time.RFC3339), "1 minute ago"},
		{"54 minutes", now.Add(-54 * time.Minute).Format(time.RFC3339), "54 minutes ago"},
		{"1 hour", now.Add(-1 * time.Hour).Format(time.RFC3339), "1 hour ago"},
		{"5 hours", now.Add(-5 * time.Hour).Format(time.RFC3339), "5 hours ago"},
		{"1 day", now.Add(-24 * time.Hour).Format(time.RFC3339), "1 day ago"},
		{"6 days", now.Add(-6 * 24 * time.Hour).Format(time.RFC3339), "6 days ago"},
		{"13 days", now.Add(-13 * 24 * time.Hour).Format(time.RFC3339), "13 days ago"},
		{"2 weeks", now.Add(-14 * 24 * time.Hour).Format(time.RFC3339), "2 weeks ago"},
		{"4 weeks", now.Add(-30 * 24 * time.Hour).Format(time.RFC3339), "4 weeks ago"},
		{"2 months", now.Add(-60 * 24 * time.Hour).Format(time.RFC3339), "2 months ago"},
		{"11 months", now.Add(-364 * 24 * time.Hour).Format(time.RFC3339), "11 months ago"},
		{"1 year", now.Add(-365 * 24 * time.Hour).Format(time.RFC3339), "1 year ago"},
		{"2 years", now.Add(-800 * 24 * time.Hour).Format(time.RFC3339), "2 years ago"},
		{"rfc3339nano", now.Add(-2 * time.Hour).Format(time.RFC3339Nano), "2 hours ago"},
		{"docker utc", now.Add(-3 * 24 * time.Hour).Format("2006-01-02 15:04:05 +0000 UTC"), "3 days ago"},
		{"docker mst", now.Add(-3 * 24 * time.Hour).In(time.FixedZone("EST", -5*3600)).Format("2006-01-02 15:04:05 -0700 MST"), "3 days ago"},
		{"unix seconds", "1797937200", "1 hour ago"}, // 2026-12-22 11:00:00 UTC (unix 1797940800 - 3600)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created := tc.created
			if tc.name == "unix seconds" {
				created = "1797937200"
				if now.Add(-1*time.Hour).Unix() != 1797937200 {
					t.Fatalf("test assumption mismatch: got unix %d", now.Add(-1*time.Hour).Unix())
				}
			}
			if got := FormatAge(created, now); got != tc.want {
				t.Errorf("FormatAge(%q) = %q, want %q", created, got, tc.want)
			}
		})
	}
}

func TestStatusFormatting(t *testing.T) {
	cases := []struct {
		kind      semver.UpdateKind
		wantGlyph string
		wantLabel string
		updatable bool
	}{
		{semver.UpdateNone, glyphUpToDate, "Up to date", false},
		{semver.UpdatePatch, glyphUpdate, "Patch", true},
		{semver.UpdateMinor, glyphUpdate, "Minor", true},
		{semver.UpdateMajor, glyphUpdate, "Major", true},
		{semver.UpdateDigest, "\U000f1377 ", "New digest", true},
		{semver.UpdateSkipped, glyphUnknown, "Skipped", false},
		{semver.UpdateError, glyphUnknown, "Error", false},
	}

	for _, tc := range cases {
		if got := IsUpdatable(tc.kind); got != tc.updatable {
			t.Errorf("IsUpdatable(%v) = %v, want %v", tc.kind, got, tc.updatable)
		}
		if got := StatusLabel(tc.kind); got != tc.wantLabel {
			t.Errorf("StatusLabel(%v) = %q, want %q", tc.kind, got, tc.wantLabel)
		}
		if got := StatusGlyph(tc.kind, true); got != tc.wantGlyph {
			t.Errorf("StatusGlyph(%v, true) = %q, want %q", tc.kind, got, tc.wantGlyph)
		}
		if got := StatusGlyph(tc.kind, false); got != "" {
			t.Errorf("StatusGlyph(%v, false) = %q, want empty", tc.kind, got)
		}

		withIcons := FormatStatus(tc.kind, true)
		noIcons := FormatStatus(tc.kind, false)
		if tc.kind == semver.UpdateSkipped {
			if withIcons != "" {
				t.Errorf("FormatStatus(%v, true) = %q, want empty", tc.kind, withIcons)
			}
			if noIcons != "" {
				t.Errorf("FormatStatus(%v, false) = %q, want empty", tc.kind, noIcons)
			}
			continue
		}
		if !strings.Contains(withIcons, tc.wantGlyph) || !strings.Contains(withIcons, tc.wantLabel) {
			t.Errorf("FormatStatus(%v, true) = %q, want glyph %q and label %q", tc.kind, withIcons, tc.wantGlyph, tc.wantLabel)
		}
		if strings.Contains(noIcons, tc.wantGlyph) || !strings.Contains(noIcons, tc.wantLabel) {
			t.Errorf("FormatStatus(%v, false) = %q, want no glyph and label %q", tc.kind, noIcons, tc.wantLabel)
		}
	}
}

func TestFormatStatus(t *testing.T) {
	if got := FormatStatus(semver.UpdateSkipped, true); got != "" {
		t.Errorf("FormatStatus(UpdateSkipped, true) = %q, want empty", got)
	}
	if got := FormatStatus(semver.UpdateSkipped, false); got != "" {
		t.Errorf("FormatStatus(UpdateSkipped, false) = %q, want empty", got)
	}
	if got := StatusLabel(semver.UpdateSkipped); got != "Skipped" {
		t.Errorf("StatusLabel(UpdateSkipped) = %q, want %q", got, "Skipped")
	}

	if gotFG := StatusStyle(semver.UpdateDigest).GetForeground(); gotFG != colorCyan {
		t.Errorf("StatusStyle(UpdateDigest) foreground = %v, want colorCyan (%v)", gotFG, colorCyan)
	}
	if gotFG := StatusStyle(semver.UpdatePatch).GetForeground(); gotFG != colorBlue {
		t.Errorf("StatusStyle(UpdatePatch) foreground = %v, want colorBlue (%v)", gotFG, colorBlue)
	}
	if gotFG := StatusStyle(semver.UpdateMajor).GetForeground(); gotFG != colorMagenta {
		t.Errorf("StatusStyle(UpdateMajor) foreground = %v, want colorMagenta (%v)", gotFG, colorMagenta)
	}

	digestWithIcons := FormatStatus(semver.UpdateDigest, true)
	wantDigest := styleStatusCyan.Render(glyphDigest + "New digest")
	if digestWithIcons != wantDigest {
		t.Errorf("FormatStatus(UpdateDigest, true) = %q, want %q", digestWithIcons, wantDigest)
	}
	if !strings.Contains(digestWithIcons, "\x1b[36m") || strings.Contains(digestWithIcons, "\x1b[34m") {
		t.Errorf("FormatStatus(UpdateDigest, true) = %q, want cyan ANSI 36 and not blue ANSI 34", digestWithIcons)
	}

	patchWithIcons := FormatStatus(semver.UpdatePatch, true)
	wantPatch := styleStatusBlue.Render(glyphUpdate + "Patch")
	if patchWithIcons != wantPatch {
		t.Errorf("FormatStatus(UpdatePatch, true) = %q, want %q", patchWithIcons, wantPatch)
	}
	if !strings.Contains(patchWithIcons, "\x1b[34m") {
		t.Errorf("FormatStatus(UpdatePatch, true) = %q, want blue ANSI 34", patchWithIcons)
	}

	majorWithIcons := FormatStatus(semver.UpdateMajor, true)
	wantMajor := styleStatusMagenta.Render(glyphUpdate + "Major")
	if majorWithIcons != wantMajor {
		t.Errorf("FormatStatus(UpdateMajor, true) = %q, want %q", majorWithIcons, wantMajor)
	}
	if !strings.Contains(majorWithIcons, "\x1b[35m") || strings.Contains(majorWithIcons, "\x1b[31m") {
		t.Errorf("FormatStatus(UpdateMajor, true) = %q, want magenta ANSI 35 and not red ANSI 31", majorWithIcons)
	}

	majorNoIcons := FormatStatus(semver.UpdateMajor, false)
	wantMajorNoIcons := styleStatusMagenta.Render("Major")
	if majorNoIcons != wantMajorNoIcons {
		t.Errorf("FormatStatus(UpdateMajor, false) = %q, want %q", majorNoIcons, wantMajorNoIcons)
	}
	if !strings.Contains(majorNoIcons, "\x1b[35m") || strings.Contains(majorNoIcons, "\x1b[31m") {
		t.Errorf("FormatStatus(UpdateMajor, false) = %q, want magenta ANSI 35 and not red ANSI 31", majorNoIcons)
	}
}

func TestFormatColumns(t *testing.T) {
	semverRes := registry.CheckResult{
		Reference:    "nextcloud:25.0.13-apache",
		CurrentTag:   "25.0.13-apache",
		LatestTag:    "31.0.0-apache",
		NewReference: "nextcloud:31.0.0-apache",
		Kind:         semver.UpdateMajor,
	}
	if got := ImageName(semverRes.Reference); got != "nextcloud" {
		t.Errorf("ImageName = %q, want %q", got, "nextcloud")
	}
	if got := FormatTag(semverRes); got != "25.0.13-apache" {
		t.Errorf("FormatTag = %q, want %q", got, "25.0.13-apache")
	}
	if got := FormatLatest(semverRes); got != "31.0.0-apache" {
		t.Errorf("FormatLatest = %q, want %q", got, "31.0.0-apache")
	}

	digestRes := registry.CheckResult{
		Reference:     "ghcr.io/org/app:latest",
		CurrentTag:    "latest",
		LatestTag:     "latest",
		NewReference:  "ghcr.io/org/app:latest",
		CurrentDigest: "sha256:abc1234567890",
		RemoteDigest:  "sha256:def5678901234",
		Kind:          semver.UpdateDigest,
	}
	if got := ImageName(digestRes.Reference); got != "ghcr.io/org/app" {
		t.Errorf("ImageName = %q, want %q", got, "ghcr.io/org/app")
	}
	if got := FormatTag(digestRes); got != "latest" {
		t.Errorf("FormatTag(digest) = %q, want %q", got, "latest")
	}
	if got := FormatLatest(digestRes); got != "@def5678" {
		t.Errorf("FormatLatest(digest) = %q, want %q", got, "@def5678")
	}

	pinnedRes := registry.CheckResult{
		Reference: "alpine@sha256:1234567890abcdef",
		Kind:      semver.UpdateSkipped,
	}
	if got := FormatTag(pinnedRes); got != "@1234567" {
		t.Errorf("FormatTag(pinned) = %q, want %q", got, "@1234567")
	}
	if got := FormatLatest(pinnedRes); got != "" {
		t.Errorf("FormatLatest(skipped) = %q, want empty", got)
	}

	upToDate := registry.CheckResult{
		Reference:  "redis:7.2.4",
		CurrentTag: "7.2.4",
		LatestTag:  "7.2.4",
		Kind:       semver.UpdateNone,
	}
	if got := FormatLatest(upToDate); got != "" {
		t.Errorf("FormatLatest(upToDate) = %q, want empty", got)
	}

	errRes := registry.CheckResult{
		Reference: "broken:1.0.0",
		Kind:      semver.UpdateError,
	}
	if got := FormatLatest(errRes); got != "" {
		t.Errorf("FormatLatest(error) = %q, want empty", got)
	}
}

func TestProgressiveScanAndInPlaceUpdates(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   false,
		Now:     func() time.Time { return now },
	})

	// Initial scanning view with 0 rows still renders header, checking status, and quit help.
	initialView := stripANSI(m.View().Content)
	if !strings.Contains(initialView, "buoy · docker · 0 images · 0 updates") {
		t.Fatalf("initial scanning view missing empty header:\n%s", initialView)
	}
	if !strings.Contains(initialView, "Checking local images... (0/0)") {
		t.Fatalf("initial scanning view missing checking status:\n%s", initialView)
	}
	if !strings.Contains(initialView, "[q] quit") {
		t.Fatalf("initial scanning view missing quit help:\n%s", initialView)
	}

	// Step 1: scanImagesMsg arrives with unsorted images -> sorted and pre-populated with Checking: true.
	next, _ := m.Update(scanImagesMsg{
		images: []runtime.LocalImage{
			{Reference: "app:10", Tag: "10", Size: "200MB", Created: now.Add(-5 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"app@sha256:aaa"}},
			{Reference: "app:2", Tag: "2", Size: "120MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"app@sha256:bbb"}},
		},
	})
	m = next.(Model)

	if m.state != stateScanning {
		t.Fatalf("state = %v, want stateScanning", m.state)
	}
	if len(m.rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2", len(m.rows))
	}
	if m.rows[0].Image.Reference != "app:2" || m.rows[1].Image.Reference != "app:10" {
		t.Fatalf("rows not naturally sorted: %+v", m.rows)
	}
	for i, row := range m.rows {
		if !row.Checking {
			t.Errorf("row %d Checking = false, want true", i)
		}
	}

	scanView := m.View().Content
	for _, want := range []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS", "120MB", "2 days ago", "200MB", "5 hours ago", "Checking", "buoy", "2 images · 0 updates · 320MB on disk"} {
		if !strings.Contains(scanView, want) {
			t.Errorf("scanning view missing %q:\n%s", want, scanView)
		}
	}
	assertHeaderOrder(t, scanView, []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS"})

	plainScanView := stripANSI(scanView)
	if strings.Contains(plainScanView, "What will change") {
		t.Errorf("scanning view unexpectedly contains detail box:\n%s", plainScanView)
	}
	if strings.Contains(plainScanView, "Checking local images...") {
		t.Errorf("scanning view unexpectedly renders 'Checking local images...' below table:\n%s", plainScanView)
	}
	if count := strings.Count(plainScanView, "320MB on disk"); count != 1 {
		t.Errorf("scanning view disk summary count = %d, want 1 (header only, no bottom summary):\n%s", count, plainScanView)
	}

	rawScanTitle, _, _ := strings.Cut(scanView, "\n")
	plainScanTitle := stripANSI(rawScanTitle)
	if !strings.Contains(plainScanTitle, "buoy · docker · 2 images · 0 updates · 320MB on disk") || !strings.HasSuffix(plainScanTitle, "0/2") {
		t.Errorf("scanning title line = %q, want summary and trailing 0/2", plainScanTitle)
	}
	var rawScanTableTop string
	for _, line := range strings.Split(scanView, "\n") {
		if strings.HasPrefix(stripANSI(line), "╭") {
			rawScanTableTop = line
			break
		}
	}
	if rawScanTableTop == "" {
		t.Fatalf("scanning view missing table top border:\n%s", plainScanView)
	}
	if lipgloss.Width(rawScanTitle) != lipgloss.Width(rawScanTableTop) {
		t.Errorf("scanning title width = %d, want alignment with table top width %d:\ntitle: %q\ntable: %q",
			lipgloss.Width(rawScanTitle), lipgloss.Width(rawScanTableTop), plainScanTitle, stripANSI(rawScanTableTop))
	}

	idxHeaderTotal := strings.Index(plainScanView, "buoy · docker · 2 images · 0 updates · 320MB on disk")
	idxTable := strings.Index(plainScanView, "╭")
	idxTableEnd := strings.LastIndex(plainScanView, "╯")
	idxHelp := strings.Index(plainScanView, "[↑/↓ j/k] move")
	if idxHeaderTotal < 0 || idxTable < 0 || idxTableEnd < 0 || idxHelp < 0 {
		t.Fatalf("scanning view missing expected sections (header=%d table=%d tableEnd=%d help=%d):\n%s", idxHeaderTotal, idxTable, idxTableEnd, idxHelp, plainScanView)
	}
	if !(idxHeaderTotal < idxTable && idxTableEnd < idxHelp) {
		t.Errorf("scanning view sections out of order (header=%d, table=%d, tableEnd=%d, help=%d):\n%s", idxHeaderTotal, idxTable, idxTableEnd, idxHelp, plainScanView)
	}

	// Cannot select row while still checking.
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if len(m.selected) != 0 {
		t.Fatalf("expected checking row not to be selectable, got %v", m.selected)
	}

	// Step 2: scanProgressMsg arrives out of order (index 1 first) -> updates in-place without reordering!
	next, _ = m.Update(scanProgressMsg{
		index: 1,
		result: registry.CheckResult{
			Reference:    "app:10",
			CurrentTag:   "10",
			LatestTag:    "11",
			NewReference: "app:11",
			Kind:         semver.UpdateMajor,
		},
	})
	m = next.(Model)
	if m.state != stateScanning {
		t.Fatalf("state = %v, want stateScanning while row 0 is still checking", m.state)
	}
	if !m.rows[0].Checking || m.rows[1].Checking {
		t.Fatalf("unexpected Checking states: row0=%v row1=%v", m.rows[0].Checking, m.rows[1].Checking)
	}
	if m.rows[0].Image.Reference != "app:2" || m.rows[1].Image.Reference != "app:10" {
		t.Fatalf("rows reordered unexpectedly: %v, %v", m.rows[0].Image.Reference, m.rows[1].Image.Reference)
	}
	midScanView := m.View().Content
	rawMidTitle, _, _ := strings.Cut(midScanView, "\n")
	plainMidTitle := stripANSI(rawMidTitle)
	if !strings.Contains(plainMidTitle, "buoy · docker · 2 images · 1 updates · 320MB on disk") || !strings.HasSuffix(plainMidTitle, "1/2") {
		t.Errorf("mid-scan title line = %q, want summary and trailing 1/2", plainMidTitle)
	}
	if strings.Contains(stripANSI(midScanView), "Checking local images...") {
		t.Errorf("mid-scan view unexpectedly contains 'Checking local images...':\n%s", stripANSI(midScanView))
	}
	var rawMidTableTop string
	for _, line := range strings.Split(midScanView, "\n") {
		if strings.HasPrefix(stripANSI(line), "╭") {
			rawMidTableTop = line
			break
		}
	}
	if lipgloss.Width(rawMidTitle) != lipgloss.Width(rawMidTableTop) {
		t.Errorf("mid-scan title width = %d, want alignment with table top width %d", lipgloss.Width(rawMidTitle), lipgloss.Width(rawMidTableTop))
	}

	// Narrow terminal fallback: when table width is narrower than leftHeader + 1 + rightProgress, keep at least 1 space gap.
	narrowModel := m
	narrowModel.width = 40
	rawNarrowTitle, _, _ := strings.Cut(narrowModel.View().Content, "\n")
	plainNarrowTitle := stripANSI(rawNarrowTitle)
	if !strings.Contains(plainNarrowTitle, "320MB on disk ") || !strings.HasSuffix(plainNarrowTitle, "1/2") {
		t.Errorf("narrow scanning title line = %q, expected non-overlapping 1-space gap before spinner and 1/2", plainNarrowTitle)
	}

	// Can navigate and select row 1 while row 0 is still checking!
	next, _ = m.Update(keyRune('j'))
	m = next.(Model)
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.cursor)
	}
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if !m.selected[1] {
		t.Fatalf("expected row 1 to be selectable while row 0 is still checking, selected=%v", m.selected)
	}

	// Step 3: row 0 completes, then scanDoneMsg arrives -> transitions to stateReady preserving selection.
	next, _ = m.Update(scanProgressMsg{
		index: 0,
		result: registry.CheckResult{
			Reference:  "app:2",
			CurrentTag: "2",
			LatestTag:  "2",
			Kind:       semver.UpdateNone,
		},
	})
	m = next.(Model)
	next, _ = m.Update(scanDoneMsg{})
	m = next.(Model)

	if m.state != stateReady {
		t.Fatalf("state = %v, want stateReady", m.state)
	}
	if !m.selected[1] || m.cursor != 1 {
		t.Fatalf("expected cursor=1 and selected[1]=true preserved across scanDoneMsg, got cursor=%d selected=%v", m.cursor, m.selected)
	}
	plainReadyView := stripANSI(m.View().Content)
	plainReadyTitle, _, _ := strings.Cut(plainReadyView, "\n")
	if strings.Contains(plainReadyTitle, "2/2") {
		t.Errorf("ready title line unexpectedly contains scan count 2/2: %q", plainReadyTitle)
	}
	if plainReadyTitle != "buoy · docker · 2 images · 1 updates · 320MB on disk" {
		t.Errorf("ready title line = %q, want %q", plainReadyTitle, "buoy · docker · 2 images · 1 updates · 320MB on disk")
	}
	if strings.Contains(plainReadyView, "What will change") {
		t.Errorf("ready view unexpectedly contains detail box:\n%s", plainReadyView)
	}
	if !strings.Contains(plainReadyView, "buoy · docker · 2 images · 1 updates · 320MB on disk") {
		t.Errorf("ready view missing header disk summary:\n%s", plainReadyView)
	}
	if count := strings.Count(plainReadyView, "320MB on disk"); count != 1 {
		t.Errorf("ready view disk summary count = %d, want 1 (header only, no bottom summary):\n%s", count, plainReadyView)
	}
	idxReadyTable := strings.Index(plainReadyView, "╭")
	if idxReadyTable < 0 {
		t.Fatalf("ready view missing table:\n%s", plainReadyView)
	}
	if scanOffset, readyOffset := strings.Count(plainScanView[:idxTable], "\n"), strings.Count(plainReadyView[:idxReadyTable], "\n"); scanOffset != readyOffset {
		t.Errorf("table top line offset changed from scanning (%d) to ready (%d)", scanOffset, readyOffset)
	}
}

func TestSelectionAndConfirmationGate(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	rt := &fakeRuntime{
		kind: runtime.KindDocker,
		images: []runtime.LocalImage{
			{Reference: "redis:7.2.4", Tag: "7.2.4", Size: "130MB", Created: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"redis@sha256:111"}},
			{Reference: "nextcloud:25.0.13-apache", Tag: "25.0.13-apache", Size: "1.1GB", Created: now.Add(-3 * 24 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"nextcloud@sha256:222"}},
			{Reference: "nginx:1.24.0", Tag: "1.24.0", Size: "187MB", Created: now.Add(-6 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"nginx@sha256:333"}},
		},
	}
	checker := &fakeChecker{
		results: []registry.CheckResult{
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
			{
				Reference:    "nginx:1.24.0",
				CurrentTag:   "1.24.0",
				LatestTag:    "1.24.1",
				NewReference: "nginx:1.24.1",
				Kind:         semver.UpdatePatch,
			},
		},
	}

	m := NewModel(context.Background(), Options{
		Runtime: rt,
		Checker: checker,
		Icons:   true,
		Now:     func() time.Time { return now },
	})

	// Run Init and drain scan stream to reach stateReady.
	m, _ = drainCmd(m, m.Init())
	if m.state != stateReady {
		t.Fatalf("state = %v, want stateReady (%v)", m.state, stateReady)
	}
	if len(m.rows) != 3 {
		t.Fatalf("len(rows) = %d, want 3", len(m.rows))
	}
	// Rows are sorted naturally: nextcloud (0), nginx (1), redis (2).
	if m.rows[0].Image.Reference != "nextcloud:25.0.13-apache" ||
		m.rows[1].Image.Reference != "nginx:1.24.0" ||
		m.rows[2].Image.Reference != "redis:7.2.4" {
		t.Fatalf("unexpected row order: %+v", m.rows)
	}

	// Verify SIZE and AGE columns appear in interactive view.
	readyView := m.View().Content
	for _, want := range []string{"SIZE", "AGE", "1.1GB", "3 days ago", "187MB", "6 hours ago", "130MB", "10 days ago"} {
		if !strings.Contains(readyView, want) {
			t.Errorf("ready view missing %q:\n%s", want, readyView)
		}
	}

	// Move to row 2 (redis, UpdateNone): space should NOT select it.
	next, _ := m.Update(keyRune('j'))
	m = next.(Model)
	next, _ = m.Update(keyRune('j'))
	m = next.(Model)
	if m.cursor != 2 {
		t.Fatalf("cursor = %d, want 2", m.cursor)
	}
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if len(m.selected) != 0 {
		t.Fatalf("expected row 2 not to be selectable, got selected=%v", m.selected)
	}

	// Pressing enter on non-updatable row with 0 selected keeps stateReady and does not pull.
	next, _ = m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)
	if m.state != stateReady {
		t.Fatalf("expected stateReady when no updatable target, got %v", m.state)
	}

	// Select all updatable rows with 'a' -> rows 0 and 1.
	next, _ = m.Update(keyRune('a'))
	m = next.(Model)
	if !m.selected[0] || !m.selected[1] || m.selected[2] {
		t.Fatalf("unexpected selection after 'a': %v", m.selected)
	}

	// Deselect all with 'n'.
	next, _ = m.Update(keyRune('n'))
	m = next.(Model)
	if len(m.selected) != 0 {
		t.Fatalf("expected empty selection after 'n', got %v", m.selected)
	}

	// Move up to row 0 (nextcloud) and press enter without selecting -> targets row 0 in stateConfirm.
	next, _ = m.Update(keyRune('k'))
	m = next.(Model)
	next, _ = m.Update(keyRune('k'))
	m = next.(Model)
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0", m.cursor)
	}
	next, _ = m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)
	if m.state != stateConfirm {
		t.Fatalf("state = %v, want stateConfirm", m.state)
	}
	if len(rt.PulledRefs()) != 0 {
		t.Fatalf("expected 0 pulls before confirmation, got %v", rt.PulledRefs())
	}

	// Cancel with 'esc' -> back to stateReady, still 0 pulls.
	next, _ = m.Update(keySpecial(tea.KeyEsc))
	m = next.(Model)
	if m.state != stateReady {
		t.Fatalf("state = %v, want stateReady after esc", m.state)
	}
	if len(rt.PulledRefs()) != 0 {
		t.Fatalf("expected 0 pulls after esc, got %v", rt.PulledRefs())
	}

	// Toggle row 0 and row 1 with space, enter confirm, then cancel with 'n'.
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	next, _ = m.Update(keySpecial(tea.KeyDown))
	m = next.(Model)
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if !m.selected[0] || !m.selected[1] {
		t.Fatalf("expected rows 0 and 1 selected, got %v", m.selected)
	}

	next, _ = m.Update(keyRune('u'))
	m = next.(Model)
	if m.state != stateConfirm {
		t.Fatalf("state = %v, want stateConfirm", m.state)
	}
	confirmView := m.View().Content
	if !strings.Contains(confirmView, "Pull 2 image(s)? [y/enter]") {
		t.Fatalf("confirm view missing prompt, got:\n%s", confirmView)
	}

	next, _ = m.Update(keyRune('n'))
	m = next.(Model)
	if m.state != stateReady || len(rt.PulledRefs()) != 0 {
		t.Fatalf("expected cancel with 'n' to return to stateReady without pulling")
	}

	// Re-enter confirm and press 'y' -> executes pulls sequentially.
	next, _ = m.Update(keyRune('u'))
	m = next.(Model)
	next, cmd := m.Update(keyRune('y'))
	m = next.(Model)
	if m.state != stateUpdating {
		t.Fatalf("state = %v, want stateUpdating", m.state)
	}

	m, _ = drainCmd(m, cmd)
	if m.state != stateDone {
		t.Fatalf("state = %v, want stateDone", m.state)
	}
	gotPulled := rt.PulledRefs()
	wantPulled := []string{"nextcloud:31.0.0-apache", "nginx:1.24.1"}
	if len(gotPulled) != len(wantPulled) || gotPulled[0] != wantPulled[0] || gotPulled[1] != wantPulled[1] {
		t.Fatalf("pulled = %v, want %v", gotPulled, wantPulled)
	}
	if !strings.Contains(m.View().Content, "Updated 2 image(s).") {
		t.Fatalf("expected summary banner in done view, got:\n%s", m.View().Content)
	}
}

func TestPullFailureReportedPerRow(t *testing.T) {
	rt := &fakeRuntime{
		kind: runtime.KindPodman,
		images: []runtime.LocalImage{
			{Reference: "app:1.0.0", Tag: "1.0.0", RepoDigests: []string{"app@sha256:111"}},
			{Reference: "db:2.0.0", Tag: "2.0.0", RepoDigests: []string{"db@sha256:222"}},
		},
		pullFn: func(_ context.Context, ref string) error {
			if ref == "db:2.1.0" {
				return errors.New("registry timeout")
			}
			return nil
		},
	}
	checker := &fakeChecker{
		results: []registry.CheckResult{
			{Reference: "app:1.0.0", CurrentTag: "1.0.0", LatestTag: "1.0.1", NewReference: "app:1.0.1", Kind: semver.UpdatePatch},
			{Reference: "db:2.0.0", CurrentTag: "2.0.0", LatestTag: "2.1.0", NewReference: "db:2.1.0", Kind: semver.UpdateMinor},
		},
	}

	m := NewModel(context.Background(), Options{Runtime: rt, Checker: checker})
	m, _ = drainCmd(m, m.Init())

	next, _ := m.Update(keyRune('a'))
	m = next.(Model)
	next, _ = m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)
	next, cmd := m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)
	m, _ = drainCmd(m, cmd)

	if m.state != stateDone {
		t.Fatalf("state = %v, want stateDone", m.state)
	}
	if m.pullStates[0].status != pullUpdated {
		t.Errorf("row 0 pull status = %v, want pullUpdated", m.pullStates[0].status)
	}
	if m.pullStates[1].status != pullFailed {
		t.Errorf("row 1 pull status = %v, want pullFailed", m.pullStates[1].status)
	}
	view := m.View().Content
	if !strings.Contains(view, "Updated 1 image(s), 1 failed.") {
		t.Errorf("expected partial failure summary, got:\n%s", view)
	}
	if !strings.Contains(view, "Failed: registry timeout") {
		t.Errorf("expected row failure message, got:\n%s", view)
	}
}

func TestPolishSubtitleSummaryAndNoDetailPanel(t *testing.T) {
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   true,
	})
	m.state = stateReady
	m.rows = []Row{
		{
			Image: runtime.LocalImage{
				ID:        "sha256:aaa111",
				Reference: "nextcloud:25.0.13-apache",
				Tag:       "25.0.13-apache",
				Size:      "1.1GB",
			},
			Result: registry.CheckResult{
				Reference:     "nextcloud:25.0.13-apache",
				CurrentTag:    "25.0.13-apache",
				LatestTag:     "31.0.0-apache",
				NewReference:  "nextcloud:31.0.0-apache",
				CurrentDigest: "sha256:abc12340000",
				RemoteDigest:  "sha256:def56780000",
				Kind:          semver.UpdateMajor,
			},
		},
		{
			Image: runtime.LocalImage{
				ID:        "sha256:bbb222",
				Reference: "alpine:latest",
				Tag:       "latest",
				Size:      "10MB",
			},
			Result: registry.CheckResult{
				Reference:     "alpine:latest",
				CurrentTag:    "latest",
				LatestTag:     "latest",
				NewReference:  "alpine:latest",
				CurrentDigest: "sha256:11111110000",
				RemoteDigest:  "sha256:22222220000",
				Kind:          semver.UpdateDigest,
			},
		},
	}

	view := m.View().Content
	plain := stripANSI(view)

	if strings.Contains(plain, "What will change") {
		t.Errorf("ready view unexpectedly contains detail box:\n%s", plain)
	}
	if strings.Contains(plain, "Total:") {
		t.Errorf("ready view unexpectedly contains 'Total:' prefix:\n%s", plain)
	}
	if !strings.Contains(plain, "buoy · docker · 2 images · 2 updates · 1.11GB on disk") {
		t.Errorf("ready view missing header summary:\n%s", plain)
	}
	if count := strings.Count(plain, "1.11GB on disk"); count != 1 {
		t.Errorf("ready view summary count = %d, want 1 (header only, no bottom summary):\n%s", count, plain)
	}
	if !strings.Contains(plain, glyphDigest+"New digest") {
		t.Errorf("ready view missing nf-md-refresh_circle digest glyph:\n%s", plain)
	}

	// Verify header subtitle uses white foreground (colorWhite / ANSI 37) rather than gray (ANSI 90).
	wantSub := styleSubtitle.Render(" · docker · 2 images · 2 updates · 1.11GB on disk")
	if !strings.Contains(view, wantSub) {
		t.Errorf("header subtitle not rendered with white styleSubtitle %q:\n%s", wantSub, view)
	}
	if gotFG := styleSubtitle.GetForeground(); gotFG != colorWhite {
		t.Errorf("styleSubtitle foreground = %v, want colorWhite (%v)", gotFG, colorWhite)
	}
	if strings.Contains(wantSub, "\x1b[90m") {
		t.Errorf("subtitle unexpectedly contains gray ANSI 90: sub=%q", wantSub)
	}

	// Verify bottom help text uses white foreground (colorWhite / ANSI 37) matching the header subtitle.
	wantHelp := styleHelp.Render("[↑/↓ j/k] move  [space] toggle  [a] all  [n] none  [enter/u] pull  [d] delete  [g] group  [r] re-scan  [q] quit")
	if !strings.Contains(view, wantHelp) {
		t.Errorf("bottom help text not rendered with white styleHelp %q:\n%s", wantHelp, view)
	}
	if gotFG := styleHelp.GetForeground(); gotFG != colorWhite {
		t.Errorf("styleHelp foreground = %v, want colorWhite (%v)", gotFG, colorWhite)
	}
	if strings.Contains(wantHelp, "\x1b[90m") {
		t.Errorf("help text unexpectedly contains gray ANSI 90: help=%q", wantHelp)
	}

	// Verify ready layout order: header summary -> table -> help line (with no bottom summary below table).
	idxSummary := strings.Index(plain, "2 images · 2 updates · 1.11GB on disk")
	idxTableStart := strings.Index(plain, "╭")
	idxTableEnd := strings.LastIndex(plain, "╯")
	idxHelp := strings.Index(plain, "[↑/↓ j/k] move")
	if !(idxSummary >= 0 && idxSummary < idxTableStart && idxTableEnd > idxTableStart && idxTableEnd < idxHelp) {
		t.Errorf("ready view sections out of order (summary=%d, tableStart=%d, tableEnd=%d, help=%d):\n%s", idxSummary, idxTableStart, idxTableEnd, idxHelp, plain)
	}

	m.banner = "No updates available."
	plainWithBanner := stripANSI(m.View().Content)
	idxSummaryB := strings.Index(plainWithBanner, "2 images · 2 updates · 1.11GB on disk")
	idxTableEndB := strings.LastIndex(plainWithBanner, "╯")
	idxBannerB := strings.Index(plainWithBanner, "No updates available.")
	idxHelpB := strings.Index(plainWithBanner, "[↑/↓ j/k] move")
	if !(idxSummaryB >= 0 && idxSummaryB < idxTableEndB && idxTableEndB < idxBannerB && idxBannerB < idxHelpB) {
		t.Errorf("ready view with banner out of order (summary=%d, tableEnd=%d, banner=%d, help=%d):\n%s", idxSummaryB, idxTableEndB, idxBannerB, idxHelpB, plainWithBanner)
	}
}

func TestRenderTable(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	entries := []CheckEntry{
		{
			Image: runtime.LocalImage{Reference: "redis:7.2.4", Tag: "7.2.4", Size: "130MB", Created: now.Add(-14 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:  "redis:7.2.4",
				CurrentTag: "7.2.4",
				LatestTag:  "7.2.4",
				Kind:       semver.UpdateNone,
			},
		},
		{
			Image: runtime.LocalImage{Reference: "nextcloud:25.0.13-apache", Tag: "25.0.13-apache", Size: "1.1GB", Created: now.Add(-45 * time.Minute).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:    "nextcloud:25.0.13-apache",
				CurrentTag:   "25.0.13-apache",
				LatestTag:    "31.0.0-apache",
				NewReference: "nextcloud:31.0.0-apache",
				Kind:         semver.UpdateMajor,
			},
		},
		{
			Image: runtime.LocalImage{Reference: "alpine:latest", Tag: "latest"},
			Result: registry.CheckResult{
				Reference:     "alpine:latest",
				CurrentTag:    "latest",
				LatestTag:     "latest",
				CurrentDigest: "sha256:11111119999",
				RemoteDigest:  "sha256:22222229999",
				Kind:          semver.UpdateDigest,
			},
		},
	}

	out := RenderTableAt(entries, true, now)
	for _, want := range []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS", "nextcloud", "31.0.0-apache", "1.1GB", "45 minutes ago", "130MB", "2 weeks ago", "latest", "@2222222", glyphDigest + "New digest", "Up to date", "╭", "╯", "3 images · 1.23GB on disk"} {
		if !strings.Contains(out, want) {
			t.Errorf("RenderTableAt output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Total:") {
		t.Errorf("RenderTableAt output unexpectedly contains 'Total:':\n%s", out)
	}
	assertHeaderOrder(t, out, []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS"})
	if strings.Contains(out, "TIME") {
		t.Errorf("RenderTableAt output unexpectedly contains TIME column:\n%s", out)
	}

	// Verify natural sorting in RenderTableAt: alpine < nextcloud < redis.
	idxAlpine := strings.Index(out, "alpine")
	idxNextcloud := strings.Index(out, "nextcloud")
	idxRedis := strings.Index(out, "redis")
	if !(idxAlpine < idxNextcloud && idxNextcloud < idxRedis) {
		t.Errorf("RenderTableAt not naturally sorted: alpine=%d nextcloud=%d redis=%d\n%s", idxAlpine, idxNextcloud, idxRedis, out)
	}

	outNoIcons := RenderTable(entries, false)
	if strings.Contains(outNoIcons, glyphUpdate) || strings.Contains(outNoIcons, glyphUpToDate) || strings.Contains(outNoIcons, glyphDigest) {
		t.Errorf("RenderTable(icons=false) unexpectedly contains glyphs:\n%s", outNoIcons)
	}
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func stripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

func tableHeaderAndDataRows(rendered string) (header []string, data [][]string) {
	var boundaries []int
	var lineWidth int
	for _, rawLine := range strings.Split(stripANSI(rendered), "\n") {
		if !strings.HasPrefix(rawLine, "│") || !strings.HasSuffix(rawLine, "│") {
			continue
		}
		runes := []rune(rawLine)
		if header == nil {
			lineWidth = len(runes)
			for idx, r := range runes {
				if r == '│' {
					boundaries = append(boundaries, idx)
				}
			}
			for i := 0; i+1 < len(boundaries); i++ {
				header = append(header, string(runes[boundaries[i]+1:boundaries[i+1]]))
			}
			continue
		}
		if len(runes) != lineWidth {
			continue
		}
		matchesBorders := true
		for _, b := range boundaries {
			if runes[b] != '│' {
				matchesBorders = false
				break
			}
		}
		if !matchesBorders {
			continue
		}
		var cells []string
		for i := 0; i+1 < len(boundaries); i++ {
			cells = append(cells, string(runes[boundaries[i]+1:boundaries[i+1]]))
		}
		data = append(data, cells)
	}
	return header, data
}

func assertHeaderOrder(t *testing.T, rendered string, wantHeaders []string) {
	t.Helper()
	header, _ := tableHeaderAndDataRows(rendered)
	if len(header) < len(wantHeaders) {
		t.Fatalf("expected at least %d header cells, got %v\n%s", len(wantHeaders), header, rendered)
	}
	// Match non-empty header labels in order from left to right.
	var got []string
	for _, cell := range header {
		if trimmed := strings.TrimSpace(cell); trimmed != "" {
			got = append(got, trimmed)
		}
	}
	if !reflect.DeepEqual(got, wantHeaders) {
		t.Errorf("header column order = %v, want %v\n%s", got, wantHeaders, rendered)
	}
}

func assertColumnRightAligned(t *testing.T, rendered string, colIdx int, wantValues []string) {
	t.Helper()
	_, data := tableHeaderAndDataRows(rendered)
	if len(data) != len(wantValues) {
		t.Fatalf("got %d data rows, want %d\n%s", len(data), len(wantValues), rendered)
	}
	var expectedWidth int
	for i, row := range data {
		if colIdx >= len(row) {
			t.Fatalf("row %d has %d columns, want colIdx %d", i, len(row), colIdx)
		}
		cell := row[colIdx]
		if i == 0 {
			expectedWidth = len([]rune(cell))
		} else if len([]rune(cell)) != expectedWidth {
			t.Errorf("row %d cell %q width = %d, want %d", i, cell, len([]rune(cell)), expectedWidth)
		}
		// Right-aligned with Padding(0, 1): ends with "<val> " and any extra space is on the left.
		wantSuffix := wantValues[i] + " "
		if !strings.HasSuffix(cell, wantSuffix) {
			t.Errorf("row %d size cell = %q, want right-aligned suffix %q\n%s", i, cell, wantSuffix, rendered)
		}
		prefix := strings.TrimSuffix(cell, wantSuffix)
		if strings.Trim(prefix, " ") != "" || len(prefix) < 1 {
			t.Errorf("row %d size cell = %q has unexpected left padding %q\n%s", i, cell, prefix, rendered)
		}
	}
}

func TestTableColumnOrderAndRightAlignedSize(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	entries := []CheckEntry{
		{
			Image: runtime.LocalImage{Reference: "alpine:3.19", Tag: "3.19", Size: "8.66MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:  "alpine:3.19",
				CurrentTag: "3.19",
				LatestTag:  "3.19",
				Kind:       semver.UpdateNone,
			},
		},
		{
			Image: runtime.LocalImage{Reference: "nextcloud:25.0.13", Tag: "25.0.13", Size: "1.54GB", Created: now.Add(-3 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:    "nextcloud:25.0.13",
				CurrentTag:   "25.0.13",
				LatestTag:    "31.0.0",
				NewReference: "nextcloud:31.0.0",
				Kind:         semver.UpdateMajor,
			},
		},
		{
			Image: runtime.LocalImage{Reference: "nginx:1.24.0", Tag: "1.24.0", Size: "214MB", Created: now.Add(-6 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:    "nginx:1.24.0",
				CurrentTag:   "1.24.0",
				LatestTag:    "1.24.1",
				NewReference: "nginx:1.24.1",
				Kind:         semver.UpdatePatch,
			},
		},
		{
			Image: runtime.LocalImage{Reference: "scratch:latest", Tag: "latest", Size: ""},
			Result: registry.CheckResult{
				Reference:  "scratch:latest",
				CurrentTag: "latest",
				Kind:       semver.UpdateSkipped,
			},
		},
	}

	// Non-interactive table: IMAGE | TAG | LATEST | SIZE | AGE | STATUS, SIZE is column 3.
	rendered := RenderTableAt(entries, false, now)
	assertHeaderOrder(t, rendered, []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS"})
	// Naturally sorted: alpine, nextcloud, nginx, scratch.
	assertColumnRightAligned(t, rendered, 3, []string{"8.66MB", "1.54GB", "214MB", "-"})

	// Interactive table: "" | IMAGE | TAG | LATEST | SIZE | AGE | STATUS, SIZE is column 4.
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   false,
		Now:     func() time.Time { return now },
	})
	m.state = stateReady
	m.cursor = 1 // cursor on nextcloud (1.54GB) to exercise cursor row style too
	m.rows = []Row{
		{Image: entries[0].Image, Result: entries[0].Result},
		{Image: entries[1].Image, Result: entries[1].Result},
		{Image: entries[2].Image, Result: entries[2].Result},
		{Image: entries[3].Image, Result: entries[3].Result},
	}

	interactive := m.renderInteractiveTable(true)
	header, _ := tableHeaderAndDataRows(interactive)
	if len(header) != 7 || strings.TrimSpace(header[0]) != "" {
		t.Fatalf("expected 7 columns with empty checkbox header, got %v\n%s", header, interactive)
	}
	assertHeaderOrder(t, interactive, []string{"IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS"})
	assertColumnRightAligned(t, interactive, 4, []string{"8.66MB", "1.54GB", "214MB", "-"})

	// Interactive table with explicit terminal width should keep SIZE right-aligned.
	m.width = 120
	interactiveWide := m.renderInteractiveTable(true)
	assertColumnRightAligned(t, interactiveWide, 4, []string{"8.66MB", "1.54GB", "214MB", "-"})
}

func TestComputeDiskSummaryAndBottomTotal(t *testing.T) {
	if got := FormatBottomTotal(nil); got != "" {
		t.Errorf("FormatBottomTotal(nil) = %q, want empty", got)
	}

	// Mockup 9-row dataset: 7 unique IDs, 2 shared IDs (245MB + 187MB = 432MB), total 1280.2MB -> 1.28GB.
	images := []runtime.LocalImage{
		{ID: "sha256:3f2c1a0", Reference: "alpine:3.20", Size: "7.8MB"},
		{ID: "sha256:a1b2c3d", Reference: "api:dev", Size: "245MB"},
		{ID: "sha256:9f8e7d6", Reference: "base-nginx:1.25", Size: "187MB"},
		{ID: "sha256:8c4e19b", Reference: "immich-server:v1.126.1", Size: "312MB"},
		{ID: "sha256:5a1f02d", Reference: "nextcloud:25.0.13-apache", Size: "216MB"},
		{ID: "sha256:a1b2c3d", Reference: "org/api:v2", Size: "245MB"},
		{ID: "sha256:e91b33c", Reference: "portainer-ce:latest", Size: "214MB"},
		{ID: "sha256:9f8e7d6", Reference: "reverse-proxy:latest", Size: "187MB"},
		{ID: "sha256:6d0a77f", Reference: "wg-easy:14", Size: "98.4MB"},
	}

	rows := make([]Row, len(images))
	for i, img := range images {
		rows[i] = Row{Image: img}
	}
	sum := ComputeDiskSummary(rows)
	if sum.TotalImages != 9 || sum.UniqueImages != 7 || sum.SharedIDCount != 2 {
		t.Fatalf("unexpected DiskSummary counts: %+v", sum)
	}
	wantTotal := "9 images (7 unique) · 1.28GB on disk (432MB shared across 2 image IDs)"
	if got := FormatBottomTotal(images); got != wantTotal {
		t.Errorf("FormatBottomTotal = %q, want %q", got, wantTotal)
	}

	// Empty IDs must never be deduplicated together.
	emptyIDs := []runtime.LocalImage{
		{Reference: "a:1", Size: "100MB"},
		{Reference: "b:1", Size: "200MB"},
	}
	if got := FormatBottomTotal(emptyIDs); got != "2 images · 300MB on disk" {
		t.Errorf("FormatBottomTotal(emptyIDs) = %q, want %q", got, "2 images · 300MB on disk")
	}

	// Header reflects deduplicated unique count and shared disk usage without detail panel or bottom summary.
	m := NewModel(context.Background(), Options{Runtime: &fakeRuntime{kind: runtime.KindDocker}, Checker: &fakeChecker{}})
	m.state = stateReady
	m.rows = []Row{
		{
			Image:  runtime.LocalImage{ID: "sha256:a1b2c3d9999", Reference: "api:dev", Tag: "dev", Size: "245MB"},
			Result: registry.CheckResult{Reference: "api:dev", CurrentTag: "dev", LatestTag: "dev", NewReference: "api:dev", CurrentDigest: "sha256:a1b2c3d9999", RemoteDigest: "sha256:c8f40129999", Kind: semver.UpdateDigest},
		},
		{
			Image:  runtime.LocalImage{ID: "sha256:a1b2c3d9999", Reference: "org/api:v2", Tag: "v2", Size: "245MB"},
			Result: registry.CheckResult{Reference: "org/api:v2", CurrentTag: "v2", LatestTag: "v2", Kind: semver.UpdateNone},
		},
	}
	view := stripANSI(m.View().Content)
	if strings.Contains(view, "What will change") {
		t.Errorf("ready view unexpectedly contains detail box:\n%s", view)
	}
	wantSharedHeader := "buoy · docker · 2 images · 1 unique · 1 updates · 245MB on disk · 245MB shared"
	if !strings.Contains(view, wantSharedHeader) {
		t.Errorf("header missing expected shared summary %q:\n%s", wantSharedHeader, view)
	}
	if count := strings.Count(view, "245MB on disk"); count != 1 {
		t.Errorf("ready view shared summary count = %d, want 1 (header only, no bottom summary):\n%s", count, view)
	}
	if idxSum, idxTbl := strings.Index(view, wantSharedHeader), strings.Index(view, "╭"); !(idxSum >= 0 && idxSum < idxTbl) {
		t.Errorf("expected shared summary in header before table (summary=%d, table=%d):\n%s", idxSum, idxTbl, view)
	}

	// RenderTableAt (buoy check) still renders FormatBottomTotal below the table.
	wantSharedSummary := "2 images (1 unique) · 245MB on disk (245MB shared across 1 image IDs)"
	tableOut := stripANSI(RenderTableAt([]CheckEntry{
		{Image: m.rows[0].Image, Result: m.rows[0].Result},
		{Image: m.rows[1].Image, Result: m.rows[1].Result},
	}, false, time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)))
	if idxTblEnd, idxTotal := strings.LastIndex(tableOut, "╯"), strings.Index(tableOut, wantSharedSummary); !(idxTblEnd >= 0 && idxTblEnd < idxTotal) {
		t.Errorf("RenderTableAt missing bottom summary below table (tableEnd=%d, total=%d):\n%s", idxTblEnd, idxTotal, tableOut)
	}
}

func TestRenderLinksRailsCrossingAndOverflow(t *testing.T) {
	// Overlapping 2-track + 3-member span + 3rd overflow group.
	input := []LinkRow{
		{ImageName: "api", ImageID: "sha256:a1b2c3d"},           // group 0 (track 0) start
		{ImageName: "base-nginx", ImageID: "sha256:9f8e7d6"},    // group 1 (track 1) start -> crosses track 0 (┼─╮)
		{ImageName: "cache", ImageID: "sha256:7f3a11c"},         // group 2 (overflow) -> ≡ 7f3a
		{ImageName: "api-staging", ImageID: "sha256:a1b2c3d"},   // group 0 middle -> ──┤ │
		{ImageName: "immich-server", ImageID: "sha256:8c4e19b"}, // unique -> │ │
		{ImageName: "org/api", ImageID: "sha256:a1b2c3d"},       // group 0 end -> ──╯ │
		{ImageName: "redis", ImageID: "sha256:7f3a11c"},         // group 2 (overflow) -> ≡ 7f3a
		{ImageName: "reverse-proxy", ImageID: "sha256:9f8e7d6"}, // group 1 end -> ────╯
	}

	res := RenderLinks(input)
	if len(res.ImageCells) != len(input) || len(res.IsDuplicate) != len(input) {
		t.Fatalf("unexpected result lengths: cells=%d dup=%d", len(res.ImageCells), len(res.IsDuplicate))
	}

	wantDup := []bool{false, false, false, true, false, true, true, true}
	if !reflect.DeepEqual(res.IsDuplicate, wantDup) {
		t.Errorf("IsDuplicate = %v, want %v", res.IsDuplicate, wantDup)
	}

	expectedWidth := lipgloss.Width(res.ImageCells[0])
	plain := make([]string, len(res.ImageCells))
	for i, cell := range res.ImageCells {
		if w := lipgloss.Width(cell); w != expectedWidth {
			t.Errorf("row %d cell %q width = %d, want uniform %d", i, stripANSI(cell), w, expectedWidth)
		}
		plain[i] = stripANSI(cell)
		if !strings.HasPrefix(plain[i], input[i].ImageName) {
			t.Errorf("row %d not flush-left: %q", i, plain[i])
		}
	}

	if !strings.Contains(plain[0], "──╮") {
		t.Errorf("row 0 expected top connector ──╮, got %q", plain[0])
	}
	if !strings.Contains(plain[1], "──┼─╮") {
		t.Errorf("row 1 expected crossing ──┼─╮, got %q", plain[1])
	}
	if !strings.Contains(plain[2], "≡ 7f3a") || !strings.Contains(plain[2], "│ │") {
		t.Errorf("row 2 expected overflow badge and │ │, got %q", plain[2])
	}
	if !strings.Contains(plain[3], "──┤ │") {
		t.Errorf("row 3 expected middle connector ──┤ │, got %q", plain[3])
	}
	if !strings.Contains(plain[4], "│ │") {
		t.Errorf("row 4 expected passing tracks │ │, got %q", plain[4])
	}
	if !strings.Contains(plain[5], "──╯ │") {
		t.Errorf("row 5 expected end connector ──╯ │, got %q", plain[5])
	}
	if !strings.Contains(plain[6], "≡ 7f3a") || !strings.HasSuffix(plain[6], "  │") {
		t.Errorf("row 6 expected overflow badge and track 1 │, got %q", plain[6])
	}
	if !strings.Contains(plain[7], "───╯") {
		t.Errorf("row 7 expected outer end ───╯, got %q", plain[7])
	}

	// Verify RenderTableAt omits * from duplicate SIZE and keeps SIZE right-aligned.
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	entries := []CheckEntry{
		{
			Image:  runtime.LocalImage{ID: "sha256:a1b2c3d", Reference: "api:dev", Tag: "dev", Size: "245MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{Reference: "api:dev", CurrentTag: "dev", LatestTag: "dev", RemoteDigest: "sha256:c8f4012", Kind: semver.UpdateDigest},
		},
		{
			Image:  runtime.LocalImage{ID: "sha256:9f8e7d6", Reference: "base-nginx:1.25", Tag: "1.25", Size: "187MB", Created: now.Add(-4 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{Reference: "base-nginx:1.25", CurrentTag: "1.25", LatestTag: "1.27", Kind: semver.UpdateMinor},
		},
		{
			Image:  runtime.LocalImage{ID: "sha256:a1b2c3d", Reference: "org/api:v2", Tag: "v2", Size: "245MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{Reference: "org/api:v2", CurrentTag: "v2", LatestTag: "v2", Kind: semver.UpdateNone},
		},
		{
			Image:  runtime.LocalImage{ID: "sha256:9f8e7d6", Reference: "reverse-proxy:latest", Tag: "latest", Size: "187MB", Created: now.Add(-4 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{Reference: "reverse-proxy:latest", CurrentTag: "latest", LatestTag: "latest", RemoteDigest: "sha256:b3a910e", Kind: semver.UpdateDigest},
		},
	}
	rendered := RenderTableAt(entries, false, now)
	assertColumnRightAligned(t, rendered, 3, []string{"245MB", "187MB", "245MB", "187MB"})
	if strings.Contains(stripANSI(rendered), "*") {
		t.Errorf("RenderTableAt unexpectedly contains '*' in output:\n%s", rendered)
	}

	// Verify interactive table also omits * from SIZE while preserving shared-ID bottom total.
	m := NewModel(context.Background(), Options{Runtime: &fakeRuntime{kind: runtime.KindDocker}, Checker: &fakeChecker{}, Icons: false, Now: func() time.Time { return now }})
	m.state = stateReady
	m.rows = []Row{
		{Image: entries[0].Image, Result: entries[0].Result},
		{Image: entries[1].Image, Result: entries[1].Result},
		{Image: entries[2].Image, Result: entries[2].Result},
		{Image: entries[3].Image, Result: entries[3].Result},
	}
	interactive := m.renderInteractiveTable(true)
	assertColumnRightAligned(t, interactive, 4, []string{"245MB", "187MB", "245MB", "187MB"})
	if strings.Contains(stripANSI(interactive), "*") {
		t.Errorf("renderInteractiveTable unexpectedly contains '*' in output:\n%s", interactive)
	}
}

func TestGroupByHashToggle(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	rt := &fakeRuntime{
		kind: runtime.KindDocker,
		images: []runtime.LocalImage{
			{ID: "sha256:3f2c1a0", Reference: "alpine:3.20", Tag: "3.20", Size: "7.8MB", RepoDigests: []string{"alpine@sha256:111"}},
			{ID: "sha256:a1b2c3d", Reference: "api:dev", Tag: "dev", Size: "245MB", RepoDigests: []string{"api@sha256:222"}},
			{ID: "sha256:9f8e7d6", Reference: "base-nginx:1.25", Tag: "1.25", Size: "187MB", RepoDigests: []string{"base-nginx@sha256:333"}},
			{ID: "sha256:a1b2c3d", Reference: "org/api:v2", Tag: "v2", Size: "245MB", RepoDigests: []string{"org/api@sha256:444"}},
			{ID: "sha256:9f8e7d6", Reference: "reverse-proxy:latest", Tag: "latest", Size: "187MB", RepoDigests: []string{"reverse-proxy@sha256:555"}},
		},
	}
	checker := &fakeChecker{
		results: []registry.CheckResult{
			{Reference: "alpine:3.20", CurrentTag: "3.20", LatestTag: "3.21", NewReference: "alpine:3.21", Kind: semver.UpdateMinor},
			{Reference: "api:dev", CurrentTag: "dev", LatestTag: "dev", NewReference: "api:dev", RemoteDigest: "sha256:c8f4012", Kind: semver.UpdateDigest},
			{Reference: "base-nginx:1.25", CurrentTag: "1.25", LatestTag: "1.27", NewReference: "base-nginx:1.27", Kind: semver.UpdateMinor},
			{Reference: "org/api:v2", CurrentTag: "v2", LatestTag: "v2", Kind: semver.UpdateNone},
			{Reference: "reverse-proxy:latest", CurrentTag: "latest", LatestTag: "latest", NewReference: "reverse-proxy:latest", CurrentDigest: "sha256:9f8e7d6", RemoteDigest: "sha256:b3a910e", Kind: semver.UpdateDigest},
		},
	}

	m := NewModel(context.Background(), Options{Runtime: rt, Checker: checker, Icons: false, Now: func() time.Time { return now }})
	m, _ = drainCmd(m, m.Init())

	readyView := stripANSI(m.View().Content)
	if !strings.Contains(readyView, "[g] group") {
		t.Fatalf("footer help missing [g] group:\n%s", readyView)
	}
	// Naturally sorted initially: alpine (0), api (1), base-nginx (2), org/api (3), reverse-proxy (4).
	if !strings.Contains(readyView, "─┼─") {
		t.Fatalf("expected rail crossing ─┼─ before grouping:\n%s", readyView)
	}

	// Move cursor to reverse-proxy (row 4) and select it.
	for range 4 {
		next, _ := m.Update(keyRune('j'))
		m = next.(Model)
	}
	next, _ := m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if m.rows[m.cursor].Image.Reference != "reverse-proxy:latest" || !m.selected[m.cursor] {
		t.Fatalf("expected cursor/selection on reverse-proxy:latest before toggle")
	}

	// Press 'g' to group by hash: alpine, api, org/api, base-nginx, reverse-proxy.
	next, _ = m.Update(keyRune('g'))
	m = next.(Model)
	if !m.groupByHash {
		t.Fatalf("expected groupByHash = true")
	}
	gotOrder := make([]string, len(m.rows))
	for i, r := range m.rows {
		gotOrder[i] = r.Image.Reference
	}
	wantGrouped := []string{"alpine:3.20", "api:dev", "org/api:v2", "base-nginx:1.25", "reverse-proxy:latest"}
	if !reflect.DeepEqual(gotOrder, wantGrouped) {
		t.Fatalf("grouped order = %v, want %v", gotOrder, wantGrouped)
	}
	// Cursor and selection must stay on reverse-proxy:latest (now index 4).
	if m.rows[m.cursor].Image.Reference != "reverse-proxy:latest" || !m.selected[m.cursor] {
		t.Fatalf("expected cursor & selection preserved on reverse-proxy:latest, cursor=%d selected=%v", m.cursor, m.selected)
	}
	groupedView := stripANSI(m.View().Content)
	_, groupedRows := tableHeaderAndDataRows(groupedView)
	for i, row := range groupedRows {
		if strings.Contains(row[1], "┼") {
			t.Errorf("grouped mode row %d IMAGE cell %q should have zero crossings:\n%s", i, row[1], groupedView)
		}
	}

	// Press 'g' again to restore natural order.
	next, _ = m.Update(keyRune('g'))
	m = next.(Model)
	if m.groupByHash {
		t.Fatalf("expected groupByHash = false")
	}
	for i, r := range m.rows {
		gotOrder[i] = r.Image.Reference
	}
	wantNatural := []string{"alpine:3.20", "api:dev", "base-nginx:1.25", "org/api:v2", "reverse-proxy:latest"}
	if !reflect.DeepEqual(gotOrder, wantNatural) {
		t.Fatalf("restored natural order = %v, want %v", gotOrder, wantNatural)
	}
}

func TestGroupByHashTogglePreservesLocalhostSort(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	rt := &fakeRuntime{
		kind: runtime.KindPodman,
		images: []runtime.LocalImage{
			{ID: "sha256:222", Reference: "localhost/uppy:latest", Tag: "latest", Size: "12MB"},
			{ID: "sha256:333", Reference: "coredns:latest", Tag: "latest", Size: "45MB", RepoDigests: []string{"coredns@sha256:333"}},
			{ID: "sha256:111", Reference: "localhost/buoy:latest", Tag: "latest", Size: "42MB"},
			{ID: "sha256:444", Reference: "mikefarah/yq:latest", Tag: "latest", Size: "18MB", RepoDigests: []string{"mikefarah/yq@sha256:444"}},
			{ID: "sha256:222", Reference: "alpine:latest", Tag: "latest", Size: "7.8MB", RepoDigests: []string{"alpine@sha256:222"}},
		},
	}
	checker := &fakeChecker{
		results: []registry.CheckResult{
			{Reference: "coredns:latest", CurrentTag: "latest", LatestTag: "latest", Kind: semver.UpdateNone},
			{Reference: "mikefarah/yq:latest", CurrentTag: "latest", LatestTag: "latest", Kind: semver.UpdateNone},
			{Reference: "alpine:latest", CurrentTag: "latest", LatestTag: "latest", Kind: semver.UpdateNone},
		},
	}

	m := NewModel(context.Background(), Options{Runtime: rt, Checker: checker, Icons: false, Now: func() time.Time { return now }})
	m, _ = drainCmd(m, m.Init())

	rowRefs := func(rows []Row) []string {
		refs := make([]string, len(rows))
		for i, r := range rows {
			refs[i] = r.Image.Reference
		}
		return refs
	}

	wantNatural := []string{
		"alpine:latest",
		"localhost/buoy:latest",
		"coredns:latest",
		"mikefarah/yq:latest",
		"localhost/uppy:latest",
	}
	if got := rowRefs(m.rows); !reflect.DeepEqual(got, wantNatural) {
		t.Fatalf("initial order = %v, want %v", got, wantNatural)
	}

	// Press 'g' to group by hash: alpine and localhost/uppy share sha256:222,
	// while remaining rows preserve stripped-localhost natural order.
	next, _ := m.Update(keyRune('g'))
	m = next.(Model)
	if !m.groupByHash {
		t.Fatalf("expected groupByHash = true")
	}
	wantGrouped := []string{
		"alpine:latest",
		"localhost/uppy:latest",
		"localhost/buoy:latest",
		"coredns:latest",
		"mikefarah/yq:latest",
	}
	if got := rowRefs(m.rows); !reflect.DeepEqual(got, wantGrouped) {
		t.Fatalf("grouped order = %v, want %v", got, wantGrouped)
	}

	// Press 'g' again to restore natural order with stripped localhost/ prefix.
	next, _ = m.Update(keyRune('g'))
	m = next.(Model)
	if m.groupByHash {
		t.Fatalf("expected groupByHash = false")
	}
	if got := rowRefs(m.rows); !reflect.DeepEqual(got, wantNatural) {
		t.Fatalf("restored natural order = %v, want %v", got, wantNatural)
	}
}

func TestPullProgressStreamingAndBar(t *testing.T) {
	rt := &fakeRuntime{
		kind: runtime.KindDocker,
		images: []runtime.LocalImage{
			{Reference: "app:1.0.0", Tag: "1.0.0", RepoDigests: []string{"app@sha256:111"}},
			{Reference: "db:2.0.0", Tag: "2.0.0", RepoDigests: []string{"db@sha256:222"}},
		},
		pullProgressFn: func(_ context.Context, ref string, onProgress func(runtime.PullProgress)) error {
			if onProgress != nil {
				onProgress(runtime.PullProgress{
					ImageRef:          ref,
					LayerID:           "a1b2c3d4",
					Status:            "Downloading",
					LayerCurrentBytes: 50_000_000,
					LayerTotalBytes:   100_000_000,
					TotalDownloaded:   50_000_000,
					TotalBytes:        100_000_000,
					LayersDone:        1,
					LayersTotal:       2,
				})
			}
			return nil
		},
	}
	checker := &fakeChecker{
		results: []registry.CheckResult{
			{Reference: "app:1.0.0", CurrentTag: "1.0.0", LatestTag: "1.0.1", NewReference: "app:1.0.1", Kind: semver.UpdatePatch},
			{Reference: "db:2.0.0", CurrentTag: "2.0.0", LatestTag: "2.1.0", NewReference: "db:2.1.0", Kind: semver.UpdateMinor},
		},
	}

	m := NewModel(context.Background(), Options{Runtime: rt, Checker: checker, Icons: false})
	m, _ = drainCmd(m, m.Init())

	// Select all and confirm pull.
	next, _ := m.Update(keyRune('a'))
	m = next.(Model)
	next, _ = m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)
	next, cmd := m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)

	// Step through stream setup & first progress event before completion to inspect live progress bar view.
	// Confirm view renders bar & layer info via direct pullProgressMsg update as well.
	next, _ = m.Update(pullProgressMsg{
		pos:    0,
		rowIdx: 0,
		progress: runtime.PullProgress{
			ImageRef:          "app:1.0.1",
			LayerID:           "deadbeef",
			Status:            "Downloading",
			LayerCurrentBytes: 25_000_000,
			LayerTotalBytes:   50_000_000,
			TotalDownloaded:   50_000_000,
			TotalBytes:        100_000_000,
			LayersDone:        1,
			LayersTotal:       2,
		},
	})
	m = next.(Model)

	updatingView := stripANSI(m.View().Content)
	for _, want := range []string{
		"Pulling app:1.0.1 (1/2)...",
		"50%",
		"50MB / 100MB",
		"Layer deadbeef: 25MB / 50MB · 1/2 layers done",
		"Pulling...",
		"Pending",
	} {
		if !strings.Contains(updatingView, want) {
			t.Errorf("updating view missing %q:\n%s", want, updatingView)
		}
	}

	// Test TotalBytes == 0 fallback (layer ratio).
	next, _ = m.Update(pullProgressMsg{
		pos:    0,
		rowIdx: 0,
		progress: runtime.PullProgress{
			ImageRef:    "app:1.0.1",
			LayerID:     "cafebabe",
			Status:      "Extracting",
			LayersDone:  2,
			LayersTotal: 4,
		},
	})
	m = next.(Model)
	fallbackView := stripANSI(m.View().Content)
	for _, want := range []string{
		"50%",
		"2/4 layers",
		"Layer cafebabe: Extracting · 2/4 layers done",
	} {
		if !strings.Contains(fallbackView, want) {
			t.Errorf("updating fallback view missing %q:\n%s", want, fallbackView)
		}
	}

	// Drain full pull stream to completion and verify both images pulled via PullImageWithProgress.
	m, seen := drainCmd(m, cmd)
	if m.state != stateDone {
		t.Fatalf("state = %v, want stateDone", m.state)
	}
	sawProgressMsg := false
	for _, msg := range seen {
		if _, ok := msg.(pullProgressMsg); ok {
			sawProgressMsg = true
			break
		}
	}
	if !sawProgressMsg {
		t.Errorf("expected pullProgressMsg to be emitted from PullImageWithProgress stream")
	}
	wantPulled := []string{"app:1.0.1", "db:2.1.0"}
	if got := rt.PulledRefs(); !reflect.DeepEqual(got, wantPulled) {
		t.Errorf("pulled = %v, want %v", got, wantPulled)
	}
}

func TestFormatCheckboxAndCompactColumnWidth(t *testing.T) {
	if got := stripANSI(FormatCheckbox(true, true)); got != "●" {
		t.Errorf("FormatCheckbox(true, true) = %q, want %q", got, "●")
	}
	if got := FormatCheckbox(true, false); got != "○" {
		t.Errorf("FormatCheckbox(true, false) = %q, want %q", got, "○")
	}
	if got := FormatCheckbox(false, false); got != " " {
		t.Errorf("FormatCheckbox(false, false) = %q, want %q", got, " ")
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   true,
		Now:     func() time.Time { return now },
	})
	m.state = stateReady
	m.width = 140
	m.cursor = 0
	m.selected = map[int]bool{0: true}
	m.rows = []Row{
		{
			Image: runtime.LocalImage{
				Reference:   "nextcloud:25.0.13-apache",
				Tag:         "25.0.13-apache",
				Size:        "1.1GB",
				Created:     now.Add(-2 * 24 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"nextcloud@sha256:aaa"},
			},
			Result: registry.CheckResult{
				Reference:    "nextcloud:25.0.13-apache",
				CurrentTag:   "25.0.13-apache",
				LatestTag:    "31.0.0-apache",
				NewReference: "nextcloud:31.0.0-apache",
				Kind:         semver.UpdateMajor,
			},
		},
		{
			Image: runtime.LocalImage{
				Reference:   "nginx:1.24.0",
				Tag:         "1.24.0",
				Size:        "187MB",
				Created:     now.Add(-5 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"nginx@sha256:bbb"},
			},
			Result: registry.CheckResult{
				Reference:    "nginx:1.24.0",
				CurrentTag:   "1.24.0",
				LatestTag:    "1.24.1",
				NewReference: "nginx:1.24.1",
				Kind:         semver.UpdatePatch,
			},
		},
		{
			Image: runtime.LocalImage{
				Reference:   "redis:7.2.4",
				Tag:         "7.2.4",
				Size:        "130MB",
				Created:     now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"redis@sha256:ccc"},
			},
			Result: registry.CheckResult{
				Reference:  "redis:7.2.4",
				CurrentTag: "7.2.4",
				LatestTag:  "7.2.4",
				Kind:       semver.UpdateNone,
			},
		},
	}

	rendered := m.renderInteractiveTable(true)
	header, data := tableHeaderAndDataRows(rendered)
	if len(data) != 3 {
		t.Fatalf("got %d rows, want 3\n%s", len(data), rendered)
	}
	if w := len([]rune(header[0])); w != 3 {
		t.Errorf("header checkbox column width = %d (%q), want 3", w, header[0])
	}
	wantCol0 := []string{" ● ", " ○ ", "   "}
	for i, row := range data {
		if w := len([]rune(row[0])); w != 3 {
			t.Errorf("row %d checkbox column width = %d (%q), want 3", i, w, row[0])
		}
		if row[0] != wantCol0[i] {
			t.Errorf("row %d checkbox cell = %q, want %q", i, row[0], wantCol0[i])
		}
		if strings.Contains(row[0], ">") {
			t.Errorf("row %d checkbox cell unexpectedly contains '>': %q", i, row[0])
		}
	}

	// Verify cursor row uses background highlight (color 236) while preserving status foreground color.
	var dataLines []string
	for _, line := range strings.Split(rendered, "\n") {
		plain := stripANSI(line)
		if strings.HasPrefix(plain, "│") && strings.Contains(plain, "Major") {
			dataLines = append(dataLines, line)
		}
	}
	if len(dataLines) != 1 {
		t.Fatalf("expected 1 cursor row line containing Major, got %d\n%s", len(dataLines), rendered)
	}
	if !strings.Contains(dataLines[0], "48;5;236") {
		t.Errorf("cursor row missing background color 236 ANSI code: %q", dataLines[0])
	}
	if !strings.Contains(dataLines[0], "\x1b[35m") {
		t.Errorf("cursor row STATUS column lost magenta foreground color ANSI code: %q", dataLines[0])
	}
}

func TestFormatImageDisplay(t *testing.T) {
	digests := []string{"repo@sha256:123456"}
	cases := []struct {
		name        string
		ref         string
		repoDigests []string
		icons       bool
		want        string
		wantPlain   string
	}{
		{"icons false aws ecr", "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:v1", digests, false, "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc", "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc"},
		{"icons false ghcr", "ghcr.io/org/app:latest", digests, false, "ghcr.io/org/app", "ghcr.io/org/app"},
		{"icons false docker library", "docker.io/library/nginx:latest", digests, false, "docker.io/library/nginx", "docker.io/library/nginx"},
		{"icons false custom", "quay.io/foo/bar:1.0", digests, false, "quay.io/foo/bar", "quay.io/foo/bar"},
		{"icons false registry.k8s.io", "registry.k8s.io/kubectl:v1.31.0", digests, false, "registry.k8s.io/kubectl", "registry.k8s.io/kubectl"},
		{"icons false local", "my-local-app:dev", nil, false, "my-local-app", "my-local-app"},

		{"local nil repoDigests", "my-local-app:dev", nil, true, styleRegLocal.Render(glyphRegLocal) + "my-local-app", glyphRegLocal + "my-local-app"},
		{"local localhost prefix", "localhost/buoy:latest", []string{}, true, styleRegLocal.Render(glyphRegLocal) + "buoy", glyphRegLocal + "buoy"},
		{"local empty repoDigests with registry prefix", "ghcr.io/org/local-dev:1.0", []string{}, true, styleRegLocal.Render(glyphRegLocal) + "ghcr.io/org/local-dev", glyphRegLocal + "ghcr.io/org/local-dev"},
		{"local empty repoDigests with unknown remote host", "registry.k8s.io/kubectl:v1.31.0", []string{}, true, styleRegLocal.Render(glyphRegLocal) + "registry.k8s.io/kubectl", glyphRegLocal + "registry.k8s.io/kubectl"},

		{"ghcr", "ghcr.io/org/app:latest", digests, true, styleRegGitHub.Render(glyphRegGitHub) + "org/app", glyphRegGitHub + "org/app"},
		{"aws private ecr", "123456789012.dkr.ecr.ap-southeast-2.amazonaws.com/platform/api:2.1.0", digests, true, styleRegAWS.Render(glyphRegAWS) + "platform/api", "\uf270 platform/api"},
		{"aws public ecr", "public.ecr.aws/docker/library/nginx:1.25", digests, true, styleRegAWS.Render(glyphRegAWS) + "docker/library/nginx", "\uf270 docker/library/nginx"},

		{"docker.io library", "docker.io/library/redis:7.2.4", digests, true, styleRegDocker.Render(glyphRegDocker) + "redis", glyphRegDocker + "redis"},
		{"docker.io org", "docker.io/myorg/api:v2", digests, true, styleRegDocker.Render(glyphRegDocker) + "myorg/api", glyphRegDocker + "myorg/api"},
		{"index.docker.io library", "index.docker.io/library/alpine:3.20", digests, true, styleRegDocker.Render(glyphRegDocker) + "alpine", glyphRegDocker + "alpine"},
		{"index.docker.io org", "index.docker.io/myorg/worker:latest", digests, true, styleRegDocker.Render(glyphRegDocker) + "myorg/worker", glyphRegDocker + "myorg/worker"},
		{"unqualified single", "nginx:1.25", digests, true, styleRegDocker.Render(glyphRegDocker) + "nginx", glyphRegDocker + "nginx"},
		{"unqualified org", "linuxserver/sonarr:latest", digests, true, styleRegDocker.Render(glyphRegDocker) + "linuxserver/sonarr", glyphRegDocker + "linuxserver/sonarr"},

		{"remote registry.k8s.io", "registry.k8s.io/kubectl:v1.31.0", digests, true, styleRegRemote.Render(glyphRegRemote) + "registry.k8s.io/kubectl", "\U000f015f registry.k8s.io/kubectl"},
		{"remote gcr.io", "gcr.io/distroless/static:nonroot", digests, true, styleRegRemote.Render(glyphRegRemote) + "gcr.io/distroless/static", "\U000f015f gcr.io/distroless/static"},
		{"custom quay.io", "quay.io/coreos/etcd:v3.5.0", digests, true, styleRegRemote.Render(glyphRegRemote) + "quay.io/coreos/etcd", "\U000f015f quay.io/coreos/etcd"},
		{"custom localhost port", "localhost:5000/my-app:dev", digests, true, styleRegRemote.Render(glyphRegRemote) + "localhost:5000/my-app", "\U000f015f localhost:5000/my-app"},
		{"local localhost prefix with repoDigests", "localhost/my-app:dev", digests, true, styleRegLocal.Render(glyphRegLocal) + "my-app", glyphRegLocal + "my-app"},
	}

	if gotColor, wantColor := styleRegRemote.GetForeground(), lipgloss.Color("#FFFFFF"); !reflect.DeepEqual(gotColor, wantColor) {
		t.Errorf("styleRegRemote.GetForeground() = %v, want %v", gotColor, wantColor)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatImageDisplay(tc.ref, tc.repoDigests, tc.icons)
			if got != tc.want {
				t.Errorf("FormatImageDisplay(%q, %v, %v) = %q, want %q", tc.ref, tc.repoDigests, tc.icons, got, tc.want)
			}
			if plain := stripANSI(got); plain != tc.wantPlain {
				t.Errorf("stripANSI(FormatImageDisplay(%q, %v, %v)) = %q, want %q", tc.ref, tc.repoDigests, tc.icons, plain, tc.wantPlain)
			}
		})
	}

	// Ensure SortImages and SortEntries continue to sort naturally by repository name.
	entries := []CheckEntry{
		{Image: runtime.LocalImage{Reference: "ghcr.io/org/app10:1.0", Tag: "1.0", RepoDigests: digests}},
		{Image: runtime.LocalImage{Reference: "123456789012.dkr.ecr.us-east-1.amazonaws.com/svc:1.0", Tag: "1.0", RepoDigests: digests}},
		{Image: runtime.LocalImage{Reference: "ghcr.io/org/app2:1.0", Tag: "1.0", RepoDigests: digests}},
	}
	SortEntries(entries)
	wantOrder := []string{
		"123456789012.dkr.ecr.us-east-1.amazonaws.com/svc:1.0",
		"ghcr.io/org/app2:1.0",
		"ghcr.io/org/app10:1.0",
	}
	for i, want := range wantOrder {
		if entries[i].Image.Reference != want {
			t.Errorf("SortEntries[%d] = %q, want %q", i, entries[i].Image.Reference, want)
		}
	}
}

func TestTruncateTextAndSingleLineImageColumn(t *testing.T) {
	if got := TruncateText("short", 10); got != "short" {
		t.Errorf("TruncateText(short, 10) = %q, want %q", got, "short")
	}
	if got := TruncateText("exactly10!", 10); got != "exactly10!" {
		t.Errorf("TruncateText(exactly10!, 10) = %q, want %q", got, "exactly10!")
	}
	if got := TruncateText("abcdefghij", 6); got != "abcde…" || lipgloss.Width(got) > 6 {
		t.Errorf("TruncateText(abcdefghij, 6) = %q (width %d), want %q", got, lipgloss.Width(got), "abcde…")
	}
	if got := TruncateText("abcdef", 1); got != "…" {
		t.Errorf("TruncateText(abcdef, 1) = %q, want %q", got, "…")
	}
	if got := TruncateText("a", 1); got != "a" {
		t.Errorf("TruncateText(a, 1) = %q, want %q", got, "a")
	}
	if got := TruncateText("abcdef", 0); got != "" {
		t.Errorf("TruncateText(abcdef, 0) = %q, want empty", got)
	}
	longAWS := "\uf270 very-long-organization-name/very-long-microservice-application-name"
	truncAWS := TruncateText(longAWS, 24)
	if !strings.HasSuffix(truncAWS, "…") || lipgloss.Width(truncAWS) > 24 {
		t.Errorf("TruncateText(longAWS, 24) = %q (width %d), want suffix … and width <= 24", truncAWS, lipgloss.Width(truncAWS))
	}

	styledAWS := styleRegAWS.Render(glyphRegAWS) + "very-long-organization-name/very-long-microservice-application-name"
	truncStyledAWS := TruncateText(styledAWS, 24)
	if lipgloss.Width(truncStyledAWS) > 24 || !strings.HasSuffix(stripANSI(truncStyledAWS), "…") {
		t.Errorf("TruncateText(styledAWS, 24) = %q (width %d), want suffix … and width <= 24", truncStyledAWS, lipgloss.Width(truncStyledAWS))
	}
	if !strings.HasPrefix(truncStyledAWS, styleRegAWS.Render(glyphRegAWS)) {
		t.Errorf("TruncateText(styledAWS, 24) corrupted styled glyph prefix: %q", truncStyledAWS)
	}
	if stripANSI(truncStyledAWS) != truncAWS {
		t.Errorf("stripANSI(TruncateText(styledAWS, 24)) = %q, want %q", stripANSI(truncStyledAWS), truncAWS)
	}

	styledFull := styleStatusBlue.Render("abcdefghijklmnopqrstuvwxyz")
	truncStyledFull := TruncateText(styledFull, 10)
	if lipgloss.Width(truncStyledFull) != 10 || stripANSI(truncStyledFull) != "abcdefghi…" {
		t.Errorf("TruncateText(styledFull, 10) = %q (plain %q, width %d), want width 10 and %q", truncStyledFull, stripANSI(truncStyledFull), lipgloss.Width(truncStyledFull), "abcdefghi…")
	}
	if !strings.HasSuffix(truncStyledFull, "\x1b[m") && !strings.HasSuffix(truncStyledFull, "\x1b[0m") {
		t.Errorf("TruncateText(styledFull, 10) missing trailing ANSI reset sequence: %q", truncStyledFull)
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	longRef1 := "123456789012.dkr.ecr.us-east-1.amazonaws.com/very-long-org-name/very-long-service-alpha-one:1.0.0"
	longRef2 := "123456789012.dkr.ecr.us-east-1.amazonaws.com/very-long-org-name/very-long-service-beta-two:1.0.0"
	entries := []CheckEntry{
		{
			Image: runtime.LocalImage{
				ID:          "sha256:aaaa1111",
				Reference:   longRef1,
				Tag:         "1.0.0",
				Size:        "200MB",
				Created:     now.Add(-2 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{longRef1 + "@sha256:1111"},
			},
			Result: registry.CheckResult{
				Reference:    longRef1,
				CurrentTag:   "1.0.0",
				LatestTag:    "1.1.0",
				NewReference: longRef1,
				Kind:         semver.UpdateMinor,
			},
		},
		{
			Image: runtime.LocalImage{
				ID:          "sha256:aaaa1111",
				Reference:   longRef2,
				Tag:         "1.0.0",
				Size:        "200MB",
				Created:     now.Add(-2 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{longRef2 + "@sha256:2222"},
			},
			Result: registry.CheckResult{
				Reference:  longRef2,
				CurrentTag: "1.0.0",
				LatestTag:  "1.0.0",
				Kind:       semver.UpdateNone,
			},
		},
	}

	// Non-interactive RenderTableAt: single line per row, truncated with "…" before rail connector.
	tableOut := RenderTableAt(entries, true, now)
	_, data := tableHeaderAndDataRows(tableOut)
	if len(data) != 2 {
		t.Fatalf("RenderTableAt wrapped rows: got %d data lines, want 2\n%s", len(data), tableOut)
	}
	for i, row := range data {
		imgCell := row[0]
		idxEllipsis := strings.Index(imgCell, "…")
		idxRail := strings.Index(imgCell, " ─")
		if idxEllipsis < 0 || idxRail < 0 || idxEllipsis > idxRail {
			t.Errorf("row %d IMAGE cell %q expected truncation '…' before rail ' ─'", i, imgCell)
		}
	}

	// Interactive table with constrained terminal width (m.width = 100): single line per row, rail intact.
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   true,
		Now:     func() time.Time { return now },
	})
	m.state = stateReady
	m.width = 100
	m.rows = []Row{
		{Image: entries[0].Image, Result: entries[0].Result},
		{Image: entries[1].Image, Result: entries[1].Result},
	}
	interactive := m.renderInteractiveTable(true)
	_, iData := tableHeaderAndDataRows(interactive)
	if len(iData) != 2 {
		t.Fatalf("renderInteractiveTable wrapped rows: got %d data lines, want 2\n%s", len(iData), interactive)
	}
	for i, row := range iData {
		imgCell := row[1]
		idxEllipsis := strings.Index(imgCell, "…")
		idxRail := strings.Index(imgCell, " ─")
		if idxEllipsis < 0 || idxRail < 0 || idxEllipsis > idxRail {
			t.Errorf("interactive row %d IMAGE cell %q expected truncation '…' before rail ' ─'", i, imgCell)
		}
	}
}

func TestRenderLinksPerComponentShortJoins(t *testing.T) {
	input := []LinkRow{
		{ImageName: "api", ImageID: "sha256:1111"},                        // 0: span A start
		{ImageName: "org/api", ImageID: "sha256:1111"},                    // 1: span A end
		{ImageName: "very-long-unrelated-microservice-name", ImageID: ""}, // 2: outside any span
		{ImageName: "db", ImageID: "sha256:2222"},                         // 3: span B start
		{ImageName: "mid", ImageID: ""},                                   // 4: inside span B
		{ImageName: "db-replica", ImageID: "sha256:2222"},                 // 5: span B end
	}

	res := RenderLinks(input)
	plain := make([]string, len(res.ImageCells))
	for i, c := range res.ImageCells {
		plain[i] = stripANSI(c)
	}

	// Span A (max width 7 -> track0Col 9): "api ─────╮" and "org/api ─╯".
	if plain[0] != "api ─────╮" {
		t.Errorf("row 0 = %q, want %q", plain[0], "api ─────╮")
	}
	if plain[1] != "org/api ─╯" {
		t.Errorf("row 1 = %q, want %q", plain[1], "org/api ─╯")
	}
	// Outside any span: unpadded.
	if plain[2] != "very-long-unrelated-microservice-name" {
		t.Errorf("row 2 = %q, want unpadded %q", plain[2], "very-long-unrelated-microservice-name")
	}
	// Span B (max width 10 -> track0Col 12): independent short joins.
	if plain[3] != "db ─────────╮" {
		t.Errorf("row 3 = %q, want %q", plain[3], "db ─────────╮")
	}
	if plain[4] != "mid         │" {
		t.Errorf("row 4 = %q, want %q", plain[4], "mid         │")
	}
	if plain[5] != "db-replica ─╯" {
		t.Errorf("row 5 = %q, want %q", plain[5], "db-replica ─╯")
	}
}

func TestInteractiveTableCompactWidthNoStretch(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   false,
		Now:     func() time.Time { return now },
	})
	m.state = stateReady
	m.width = 160
	m.rows = []Row{
		{
			Image: runtime.LocalImage{Reference: "redis:7.2.4", Tag: "7.2.4", Size: "130MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:  "redis:7.2.4",
				CurrentTag: "7.2.4",
				LatestTag:  "7.2.4",
				Kind:       semver.UpdateNone,
			},
		},
		{
			Image: runtime.LocalImage{Reference: "nginx:1.24.0", Tag: "1.24.0", Size: "187MB", Created: now.Add(-6 * time.Hour).Format(time.RFC3339)},
			Result: registry.CheckResult{
				Reference:    "nginx:1.24.0",
				CurrentTag:   "1.24.0",
				LatestTag:    "1.24.1",
				NewReference: "nginx:1.24.1",
				Kind:         semver.UpdatePatch,
			},
		},
	}

	rendered := m.renderInteractiveTable(true)
	firstLine, _, _ := strings.Cut(rendered, "\n")
	width := lipgloss.Width(firstLine)
	if width >= 100 {
		t.Fatalf("expected compact table width << 160, got %d:\n%s", width, rendered)
	}

	// Adding an image slightly wider than defaultImageMaxWidth (28) expands IMAGE only to fit it (34), still << 160.
	m.rows = append(m.rows, Row{
		Image: runtime.LocalImage{Reference: "ghcr.io/org/service-name-34-chars:1.0.0", Tag: "1.0.0", Size: "50MB", Created: now.Add(-time.Hour).Format(time.RFC3339)},
		Result: registry.CheckResult{
			Reference:  "ghcr.io/org/service-name-34-chars:1.0.0",
			CurrentTag: "1.0.0",
			LatestTag:  "1.0.0",
			Kind:       semver.UpdateNone,
		},
	})
	renderedExpanded := m.renderInteractiveTable(true)
	plainExpanded := stripANSI(renderedExpanded)
	if !strings.Contains(plainExpanded, "ghcr.io/org/service-name-34-chars") {
		t.Errorf("expected 33-char image name not to be truncated when terminal is wide:\n%s", plainExpanded)
	}
	firstLineExp, _, _ := strings.Cut(renderedExpanded, "\n")
	if w := lipgloss.Width(firstLineExp); w >= 120 {
		t.Errorf("expected table with 33-char image not to stretch to 160, got %d", w)
	}

	// Very narrow terminal triggers fallback t.Width(m.width) so table never overflows.
	m.width = 50
	renderedNarrow := m.renderInteractiveTable(true)
	firstLineNarrow, _, _ := strings.Cut(renderedNarrow, "\n")
	if w := lipgloss.Width(firstLineNarrow); w > m.width {
		t.Errorf("narrow terminal table width = %d exceeds m.width = %d", w, m.width)
	}
}

func assertCursorRowFullBg236(t *testing.T, rendered string, rowLine string) {
	t.Helper()
	if !strings.Contains(rowLine, "48;5;236") {
		t.Fatalf("cursor row missing 48;5;236 background:\n%q", rowLine)
	}

	// Determine exact rune positions of the vertical table borders from the header line.
	borderCols := make(map[int]bool)
	for _, rawLine := range strings.Split(stripANSI(rendered), "\n") {
		if strings.HasPrefix(rawLine, "│") {
			col := 0
			for _, r := range rawLine {
				if r == '│' {
					borderCols[col] = true
				}
				col++
			}
			break
		}
	}
	if len(borderCols) < 7 {
		t.Fatalf("expected at least 7 table border columns, got %d in:\n%s", len(borderCols), rendered)
	}

	bg236 := false
	runeCol := 0
	cellRunes := 0

	for i := 0; i < len(rowLine); {
		if rowLine[i] == '\x1b' && i+1 < len(rowLine) && rowLine[i+1] == '[' {
			end := strings.IndexByte(rowLine[i+2:], 'm')
			if end >= 0 {
				params := rowLine[i+2 : i+2+end]
				if params == "" {
					bg236 = false
				} else {
					parts := strings.Split(params, ";")
					for j := 0; j < len(parts); j++ {
						switch parts[j] {
						case "0", "49":
							bg236 = false
						case "38", "58":
							if j+1 < len(parts) && parts[j+1] == "5" {
								j += 2
							} else if j+1 < len(parts) && parts[j+1] == "2" {
								j += 4
							}
						case "48":
							if j+2 < len(parts) && parts[j+1] == "5" {
								bg236 = parts[j+2] == "236"
								j += 2
							} else if j+4 < len(parts) && parts[j+1] == "2" {
								bg236 = false
								j += 4
							}
						}
					}
				}
				i += 2 + end + 1
				continue
			}
		}

		r, size := utf8.DecodeRuneInString(rowLine[i:])
		i += size

		if borderCols[runeCol] {
			if r != '│' {
				t.Errorf("runeCol %d: expected border '│', got %q in %q", runeCol, r, rowLine)
			}
			if bg236 {
				t.Errorf("border rune '│' at runeCol %d unexpectedly has bg236 active in %q", runeCol, rowLine)
			}
		} else {
			cellRunes++
			if !bg236 {
				t.Errorf("runeCol %d rune %q missing active bg236 background in row %q", runeCol, r, rowLine)
			}
		}
		runeCol++
	}

	if cellRunes == 0 {
		t.Fatalf("expected cell runes in cursor row %q", rowLine)
	}
}

func TestCursorRowBackgroundPreservedAcrossStyledCells(t *testing.T) {
	// Unit checks for applyCursorRowBg on SGR reset variants.
	if got := applyCursorRowBg("plain", colorCursorBg); got != "plain" {
		t.Errorf("applyCursorRowBg(plain) = %q, want %q", got, "plain")
	}
	if got := applyCursorRowBg("\x1b[31ma\x1b[0mb", colorCursorBg); !strings.Contains(got, "\x1b[0m\x1b[1;48;5;236m") {
		t.Errorf("applyCursorRowBg did not re-apply bg after \\x1b[0m: %q", got)
	}
	if got := applyCursorRowBg("\x1b[31ma\x1b[mb", colorCursorBg); !strings.Contains(got, "\x1b[m\x1b[1;48;5;236m") {
		t.Errorf("applyCursorRowBg did not re-apply bg after \\x1b[m: %q", got)
	}
	if got := applyCursorRowBg("\x1b[31ma\x1b[0mb", nil); got != "\x1b[31ma\x1b[0mb" {
		t.Errorf("applyCursorRowBg(nil bg) modified string: %q", got)
	}

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   true,
		Now:     func() time.Time { return now },
	})
	m.state = stateReady
	m.width = 140
	m.selected = map[int]bool{1: true, 2: true}
	m.rows = []Row{
		{
			// Track 0 start: shares hash with row 2.
			Image: runtime.LocalImage{
				ID:          "sha256:aaaa1111",
				Reference:   "api:1.0.0",
				Tag:         "1.0.0",
				Size:        "245MB",
				Created:     now.Add(-2 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"api@sha256:1111"},
			},
			Result: registry.CheckResult{
				Reference:    "api:1.0.0",
				CurrentTag:   "1.0.0",
				LatestTag:    "1.1.0",
				NewReference: "api:1.1.0",
				Kind:         semver.UpdateMinor,
			},
		},
		{
			// Track 1 start (crosses track 0) with [x], Docker glyph, rail ─┼─╮, and red Major status.
			Image: runtime.LocalImage{
				ID:          "sha256:bbbb2222",
				Reference:   "ghcr.io/org/app:1.0.0",
				Tag:         "1.0.0",
				Size:        "1.1GB",
				Created:     now.Add(-3 * 24 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"ghcr.io/org/app@sha256:2222"},
			},
			Result: registry.CheckResult{
				Reference:    "ghcr.io/org/app:1.0.0",
				CurrentTag:   "1.0.0",
				LatestTag:    "2.0.0",
				NewReference: "ghcr.io/org/app:2.0.0",
				Kind:         semver.UpdateMajor,
			},
		},
		{
			// Track 0 end: [x], AWS glyph, rail ──╯ │, and blue Patch status.
			Image: runtime.LocalImage{
				ID:          "sha256:aaaa1111",
				Reference:   "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:1.0.0",
				Tag:         "1.0.0",
				Size:        "245MB",
				Created:     now.Add(-5 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"svc@sha256:1111"},
			},
			Result: registry.CheckResult{
				Reference:    "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:1.0.0",
				CurrentTag:   "1.0.0",
				LatestTag:    "1.0.1",
				NewReference: "123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:1.0.1",
				Kind:         semver.UpdatePatch,
			},
		},
		{
			// Track 1 end: UpdateSkipped (empty LATEST and STATUS cells) with passing/ending rail.
			Image: runtime.LocalImage{
				ID:          "sha256:bbbb2222",
				Reference:   "nginx:1.25.0",
				Tag:         "1.25.0",
				Size:        "187MB",
				Created:     now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
				RepoDigests: []string{"nginx@sha256:2222"},
			},
			Result: registry.CheckResult{
				Reference:  "nginx:1.25.0",
				CurrentTag: "1.25.0",
				Kind:       semver.UpdateSkipped,
			},
		},
	}

	findDataLines := func(rendered string) []string {
		var out []string
		headerSeen := false
		for _, line := range strings.Split(rendered, "\n") {
			plain := stripANSI(line)
			if !strings.HasPrefix(plain, "│") {
				continue
			}
			if !headerSeen {
				headerSeen = true
				continue
			}
			out = append(out, line)
		}
		return out
	}

	// Test cursor on each row (including crossing rail, AWS glyph + rail, and empty skipped cells).
	for cursorIdx := range m.rows {
		m.cursor = cursorIdx
		rendered := m.renderInteractiveTable(true)
		dataLines := findDataLines(rendered)
		if len(dataLines) != len(m.rows) {
			t.Fatalf("cursor=%d: got %d data lines, want %d\n%s", cursorIdx, len(dataLines), len(m.rows), rendered)
		}
		assertCursorRowFullBg236(t, rendered, dataLines[cursorIdx])
		for otherIdx, line := range dataLines {
			if otherIdx != cursorIdx && strings.Contains(line, "48;5;236") {
				t.Errorf("cursor=%d: non-cursor row %d unexpectedly has bg236: %q", cursorIdx, otherIdx, line)
			}
		}
	}

	// Verify cursor row preserves bg236 when checking (spinner + Checking) and pulling (spinner + Pulling...).
	m.cursor = 1
	m.rows[1].Checking = true
	checkingRendered := m.renderInteractiveTable(true)
	checkingLines := findDataLines(checkingRendered)
	assertCursorRowFullBg236(t, checkingRendered, checkingLines[1])
	if !strings.Contains(checkingLines[1], "\x1b[90m") {
		t.Errorf("checking cursor row lost gray foreground on Checking label: %q", checkingLines[1])
	}

	m.rows[1].Checking = false
	m.pullStates = map[int]pullState{1: {status: pullPulling}}
	pullingRendered := m.renderInteractiveTable(true)
	pullingLines := findDataLines(pullingRendered)
	assertCursorRowFullBg236(t, pullingRendered, pullingLines[1])

	// Verify narrow terminal width (triggers t.Width(m.width) truncation) also preserves bg236 across all 7 columns.
	m.pullStates = nil
	m.width = 80
	narrowRendered := m.renderInteractiveTable(true)
	narrowLines := findDataLines(narrowRendered)
	assertCursorRowFullBg236(t, narrowRendered, narrowLines[1])
}

func TestSpinnersIconsAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("icons enabled uses ping-pong slice and rotating clock", func(t *testing.T) {
		m := NewModel(context.Background(), Options{
			Runtime: &fakeRuntime{kind: runtime.KindDocker},
			Checker: &fakeChecker{},
			Icons:   true,
			Now:     func() time.Time { return now },
		})

		wantSliceFrames := []string{
			"\U000f0a9e", "\U000f0a9f", "\U000f0aa0", "\U000f0aa1",
			"\U000f0aa2", "\U000f0aa3", "\U000f0aa4", "\U000f0aa5",
			"\U000f0aa4", "\U000f0aa3", "\U000f0aa2", "\U000f0aa1",
			"\U000f0aa0", "\U000f0a9f",
		}
		for _, kind := range []semver.UpdateKind{semver.UpdateNone, semver.UpdatePatch, semver.UpdateDigest} {
			g := StatusGlyph(kind, true)
			if lw, aw := lipgloss.Width(g), ansi.StringWidth(g); lw != 2 || aw != 2 {
				t.Fatalf("StatusGlyph(%v, true) = %q has widths (lipgloss=%d, ansi=%d), want (2, 2)", kind, g, lw, aw)
			}
		}

		for i, want := range wantSliceFrames {
			view := m.spinner.View()
			if !strings.Contains(view, "\x1b[90m") {
				t.Fatalf("spinner frame %d view = %q, want colorGray (\\x1b[90m)", i, view)
			}
			if got := stripANSI(view); got != want {
				t.Fatalf("spinner frame %d = %q, want %q", i, got, want)
			}
			if lw, aw := lipgloss.Width(view), ansi.StringWidth(view); lw != 1 || aw != 1 {
				t.Fatalf("spinner frame %d widths = (lipgloss=%d, ansi=%d), want (1, 1)", i, lw, aw)
			}
			prefix := view + styleStatusGray.Render(" ")
			if lw, aw := lipgloss.Width(prefix), ansi.StringWidth(prefix); lw != 2 || aw != 2 {
				t.Fatalf("spinner frame %d prefix widths = (lipgloss=%d, ansi=%d), want (2, 2)", i, lw, aw)
			}
			next, _ := m.Update(m.spinner.Tick())
			m = next.(Model)
		}
		if got := stripANSI(m.spinner.View()); got != wantSliceFrames[0] {
			t.Fatalf("spinner wrapped frame = %q, want %q", got, wantSliceFrames[0])
		}

		wantClockFrames := []string{
			"\U000f143f", "\U000f1440", "\U000f1441", "\U000f1442",
			"\U000f1443", "\U000f1444", "\U000f1445", "\U000f1446",
			"\U000f1447", "\U000f1448", "\U000f1449", "\U000f144a",
		}
		for i, want := range wantClockFrames {
			view := m.titleSpinner.View()
			if !strings.Contains(view, "\x1b[37m") {
				t.Fatalf("titleSpinner frame %d view = %q, want colorWhite (\\x1b[37m)", i, view)
			}
			if got := stripANSI(view); got != want {
				t.Fatalf("titleSpinner frame %d = %q, want %q", i, got, want)
			}
			if lw, aw := lipgloss.Width(view), ansi.StringWidth(view); lw != 1 || aw != 1 {
				t.Fatalf("titleSpinner frame %d widths = (lipgloss=%d, ansi=%d), want (1, 1)", i, lw, aw)
			}
			next, _ := m.Update(m.titleSpinner.Tick())
			m = next.(Model)
		}
		if got := stripANSI(m.titleSpinner.View()); got != wantClockFrames[0] {
			t.Fatalf("titleSpinner wrapped frame = %q, want %q", got, wantClockFrames[0])
		}

		// During stateScanning with 0 rows, body uses ping-pong slice spinner.
		emptyScanPlain := stripANSI(m.View().Content)
		if !strings.Contains(emptyScanPlain, wantSliceFrames[0]+" Checking local images... (0/0)") {
			t.Errorf("empty scanning view missing ping-pong slice spinner:\n%s", emptyScanPlain)
		}

		// Populate rows in stateScanning: title line uses rotating clock, Checking row uses ping-pong slice
		// and aligns with Up to date / Patch / New digest status labels across all animation frames.
		next, _ := m.Update(scanImagesMsg{
			images: []runtime.LocalImage{
				{Reference: "alpha:1.0.0", Tag: "1.0.0", Size: "100MB", Created: now.Add(-time.Hour).Format(time.RFC3339), RepoDigests: []string{"alpha@sha256:111"}},
				{Reference: "beta:1.0.0", Tag: "1.0.0", Size: "110MB", Created: now.Add(-time.Hour).Format(time.RFC3339), RepoDigests: []string{"beta@sha256:222"}},
				{Reference: "gamma:1.0.0", Tag: "1.0.0", Size: "120MB", Created: now.Add(-time.Hour).Format(time.RFC3339), RepoDigests: []string{"gamma@sha256:333"}},
				{Reference: "nginx:1.25.0", Tag: "1.25.0", Size: "187MB", Created: now.Add(-time.Hour).Format(time.RFC3339), RepoDigests: []string{"nginx@sha256:444"}},
			},
		})
		m = next.(Model)

		for idx, res := range []registry.CheckResult{
			{Reference: "alpha:1.0.0", CurrentTag: "1.0.0", Kind: semver.UpdateNone},
			{Reference: "beta:1.0.0", CurrentTag: "1.0.0", LatestTag: "1.0.1", NewReference: "beta:1.0.1", Kind: semver.UpdatePatch},
			{Reference: "gamma:1.0.0", CurrentTag: "1.0.0", Kind: semver.UpdateDigest},
		} {
			next, _ = m.Update(scanProgressMsg{index: idx, result: res})
			m = next.(Model)
		}

		// Advance titleSpinner once so it shows a distinct non-initial frame too.
		next, _ = m.Update(m.titleSpinner.Tick())
		m = next.(Model)
		wantClock := wantClockFrames[1]
		if got := stripANSI(m.titleSpinner.View()); got != wantClock {
			t.Fatalf("advanced titleSpinner = %q, want %q", got, wantClock)
		}

		var wantStatusCellWidth int
		for frameIdx, wantSlice := range wantSliceFrames {
			if got := stripANSI(m.spinner.View()); got != wantSlice {
				t.Fatalf("frame %d spinner = %q, want %q", frameIdx, got, wantSlice)
			}

			scanPlain := stripANSI(m.View().Content)
			titleLine, _, _ := strings.Cut(scanPlain, "\n")
			if !strings.HasSuffix(titleLine, wantClock+" 3/4") {
				t.Errorf("frame %d scanning title line = %q, want suffix %q", frameIdx, titleLine, wantClock+" 3/4")
			}
			if strings.Contains(titleLine, wantSlice) {
				t.Errorf("frame %d scanning title line %q unexpectedly contains ping-pong slice glyph %q", frameIdx, titleLine, wantSlice)
			}

			_, dataRows := tableHeaderAndDataRows(scanPlain)
			if len(dataRows) != 4 {
				t.Fatalf("got %d table rows, want 4\n%s", len(dataRows), scanPlain)
			}

			statusCell := dataRows[3][6]
			if !strings.Contains(statusCell, wantSlice+" Checking") {
				t.Errorf("frame %d Checking status cell = %q, want %q", frameIdx, statusCell, wantSlice+" Checking")
			}
			if strings.Contains(statusCell, wantClock) {
				t.Errorf("frame %d Checking status cell %q unexpectedly contains clock glyph %q", frameIdx, statusCell, wantClock)
			}

			cellWidth := ansi.StringWidth(statusCell)
			if frameIdx == 0 {
				wantStatusCellWidth = cellWidth
			} else if cellWidth != wantStatusCellWidth {
				t.Errorf("frame %d Checking status cell width = %d, want constant %d", frameIdx, cellWidth, wantStatusCellWidth)
			}

			// Every status label ("Up to date", "Patch", "New digest", "Checking") must start at the same display column offset.
			labelOffset := func(cell, label string) int {
				idx := strings.Index(cell, label)
				if idx < 0 {
					t.Fatalf("status cell %q missing label %q", cell, label)
				}
				return ansi.StringWidth(cell[:idx])
			}
			checkingOffset := labelOffset(statusCell, "Checking")
			for rowIdx, label := range []string{"Up to date", "Patch", "New digest"} {
				if gotOffset := labelOffset(dataRows[rowIdx][6], label); gotOffset != checkingOffset {
					t.Errorf("frame %d label %q offset = %d, want %d matching Checking (cell=%q vs checking=%q)",
						frameIdx, label, gotOffset, checkingOffset, dataRows[rowIdx][6], statusCell)
				}
			}

			next, _ = m.Update(m.spinner.Tick())
			m = next.(Model)
		}
		if got := stripANSI(m.spinner.View()); got != wantSliceFrames[0] {
			t.Fatalf("table loop wrapped frame = %q, want %q", got, wantSliceFrames[0])
		}
	})

	t.Run("icons disabled falls back to spinner.Dot", func(t *testing.T) {
		m := NewModel(context.Background(), Options{
			Runtime: &fakeRuntime{kind: runtime.KindDocker},
			Checker: &fakeChecker{},
			Icons:   false,
			Now:     func() time.Time { return now },
		})

		if !reflect.DeepEqual(m.spinner.Spinner, spinner.Dot) {
			t.Errorf("m.spinner.Spinner = %+v, want spinner.Dot (%+v)", m.spinner.Spinner, spinner.Dot)
		}
		if !reflect.DeepEqual(m.titleSpinner.Spinner, spinner.Dot) {
			t.Errorf("m.titleSpinner.Spinner = %+v, want spinner.Dot (%+v)", m.titleSpinner.Spinner, spinner.Dot)
		}
		if !strings.Contains(m.spinner.View(), "\x1b[90m") {
			t.Errorf("m.spinner.View() = %q, want colorGray (\\x1b[90m)", m.spinner.View())
		}
		if !strings.Contains(m.titleSpinner.View(), "\x1b[37m") {
			t.Errorf("m.titleSpinner.View() = %q, want colorWhite (\\x1b[37m)", m.titleSpinner.View())
		}
		if got := stripANSI(m.spinner.View()); got != spinner.Dot.Frames[0] {
			t.Errorf("m.spinner.View() = %q, want %q", got, spinner.Dot.Frames[0])
		}
		if got := stripANSI(m.titleSpinner.View()); got != spinner.Dot.Frames[0] {
			t.Errorf("m.titleSpinner.View() = %q, want %q", got, spinner.Dot.Frames[0])
		}

		next, _ := m.Update(m.spinner.Tick())
		m = next.(Model)
		next, _ = m.Update(m.titleSpinner.Tick())
		m = next.(Model)
		if got := stripANSI(m.spinner.View()); got != spinner.Dot.Frames[1] {
			t.Errorf("advanced m.spinner.View() = %q, want %q", got, spinner.Dot.Frames[1])
		}
		if got := stripANSI(m.titleSpinner.View()); got != spinner.Dot.Frames[1] {
			t.Errorf("advanced m.titleSpinner.View() = %q, want %q", got, spinner.Dot.Frames[1])
		}
	})
}

func TestLocalImagesSkipCheckingAndScanTotal(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("mixed local and remote images skip local checking and count only remote in scanTotal", func(t *testing.T) {
		checker := &fakeChecker{
			results: []registry.CheckResult{
				{
					Reference:    "m-remote:1.0.0",
					CurrentTag:   "1.0.0",
					LatestTag:    "1.0.1",
					NewReference: "m-remote:1.0.1",
					Kind:         semver.UpdatePatch,
				},
				{
					Reference:  "z-remote:2.0.0",
					CurrentTag: "2.0.0",
					LatestTag:  "2.0.0",
					Kind:       semver.UpdateNone,
				},
			},
		}
		images := []runtime.LocalImage{
			{Reference: "z-remote:2.0.0", Tag: "2.0.0", Size: "200MB", Created: now.Add(-2 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"z-remote@sha256:222"}},
			{Reference: "a-local:dev", Tag: "dev", Size: "50MB", Created: now.Add(-1 * time.Hour).Format(time.RFC3339), RepoDigests: nil},
			{Reference: "m-remote:1.0.0", Tag: "1.0.0", Size: "100MB", Created: now.Add(-3 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"m-remote@sha256:111"}},
		}

		m := NewModel(context.Background(), Options{
			Runtime: &fakeRuntime{kind: runtime.KindDocker, images: images},
			Checker: checker,
			Icons:   false,
			Now:     func() time.Time { return now },
		})

		next, cmd := m.Update(scanImagesMsg{images: images})
		m = next.(Model)

		if m.state != stateScanning {
			t.Fatalf("state = %v, want stateScanning", m.state)
		}
		if m.scanTotal != 2 {
			t.Fatalf("scanTotal = %d, want 2 (only remote images)", m.scanTotal)
		}
		if len(m.rows) != 3 {
			t.Fatalf("len(rows) = %d, want 3", len(m.rows))
		}

		// Sorted order: a-local:dev (0), m-remote:1.0.0 (1), z-remote:2.0.0 (2).
		localRow := m.rows[0]
		if localRow.Image.Reference != "a-local:dev" {
			t.Fatalf("rows[0].Reference = %q, want a-local:dev", localRow.Image.Reference)
		}
		if localRow.Checking {
			t.Errorf("local row Checking = true, want false")
		}
		wantLocalRes := registry.CheckResult{
			Reference:  "a-local:dev",
			CurrentTag: "dev",
			LatestTag:  "dev",
			Kind:       semver.UpdateSkipped,
		}
		if !reflect.DeepEqual(localRow.Result, wantLocalRes) {
			t.Errorf("local row Result = %+v, want %+v", localRow.Result, wantLocalRes)
		}
		if !m.rows[1].Checking || !m.rows[2].Checking {
			t.Errorf("remote rows Checking = (%v, %v), want (true, true)", m.rows[1].Checking, m.rows[2].Checking)
		}

		// Verify 0/2 in title and local row not rendered as Checking in the table.
		scanView := stripANSI(m.View().Content)
		titleLine, _, _ := strings.Cut(scanView, "\n")
		if !strings.HasSuffix(titleLine, "0/2") {
			t.Errorf("scanning title = %q, want suffix 0/2", titleLine)
		}
		if strings.Contains(titleLine, "0/3") {
			t.Errorf("scanning title = %q, unexpectedly contains 0/3", titleLine)
		}
		_, dataRows := tableHeaderAndDataRows(scanView)
		if len(dataRows) != 3 {
			t.Fatalf("got %d table rows, want 3\n%s", len(dataRows), scanView)
		}
		if strings.Contains(dataRows[0][6], "Checking") {
			t.Errorf("local row STATUS = %q, must not show Checking", dataRows[0][6])
		}
		if !strings.Contains(dataRows[1][6], "Checking") || !strings.Contains(dataRows[2][6], "Checking") {
			t.Errorf("remote rows STATUS = (%q, %q), want Checking", dataRows[1][6], dataRows[2][6])
		}

		// Space on local row does not report "still being checked".
		next, _ = m.Update(keySpecial(tea.KeySpace))
		m = next.(Model)
		if m.banner != "Selected image has no available update." {
			t.Errorf("banner on space = %q, want %q", m.banner, "Selected image has no available update.")
		}

		// Drain startCheckCmd: verify checker receives ONLY remote images and progress updates map to rows 1 & 2.
		var sawIndices []int
		queue := []tea.Cmd{cmd}
		midChecked := false
		for len(queue) > 0 {
			c := queue[0]
			queue = queue[1:]
			if c == nil {
				continue
			}
			msg := c()
			if msg == nil {
				continue
			}
			if pm, ok := msg.(scanProgressMsg); ok {
				sawIndices = append(sawIndices, pm.index)
			}
			nextModel, nextCmd := m.Update(msg)
			m = nextModel.(Model)
			if !midChecked && m.scanDone == 1 {
				midChecked = true
				midTitle, _, _ := strings.Cut(stripANSI(m.View().Content), "\n")
				if !strings.HasSuffix(midTitle, "1/2") {
					t.Errorf("mid-scan title = %q, want suffix 1/2", midTitle)
				}
			}
			if nextCmd != nil {
				queue = append(queue, nextCmd)
			}
		}

		if !midChecked {
			t.Fatalf("expected to observe mid-scan 1/2 progress")
		}
		if !reflect.DeepEqual(sawIndices, []int{1, 2}) {
			t.Errorf("scanProgressMsg indices = %v, want [1 2] (actual m.rows indices)", sawIndices)
		}
		if m.state != stateReady {
			t.Fatalf("state = %v, want stateReady", m.state)
		}
		if checker.Calls() != 1 {
			t.Fatalf("checker.Calls() = %d, want 1", checker.Calls())
		}
		gotInputs := checker.LastInputs()
		wantInputs := []registry.ImageInput{
			{Reference: "m-remote:1.0.0", RepoDigests: []string{"m-remote@sha256:111"}},
			{Reference: "z-remote:2.0.0", RepoDigests: []string{"z-remote@sha256:222"}},
		}
		if !reflect.DeepEqual(gotInputs, wantInputs) {
			t.Errorf("checker inputs = %+v, want %+v (local image must be excluded)", gotInputs, wantInputs)
		}
		if m.rows[0].Checking || m.rows[0].Result.Kind != semver.UpdateSkipped {
			t.Errorf("local row mutated unexpectedly: %+v", m.rows[0])
		}
		if m.rows[1].Checking || m.rows[1].Result.Kind != semver.UpdatePatch || m.rows[1].Result.LatestTag != "1.0.1" {
			t.Errorf("row 1 result = %+v, want UpdatePatch 1.0.1", m.rows[1])
		}
		if m.rows[2].Checking || m.rows[2].Result.Kind != semver.UpdateNone {
			t.Errorf("row 2 result = %+v, want UpdateNone", m.rows[2])
		}
	})

	t.Run("groupByHash maps remote indices to post-sort rows", func(t *testing.T) {
		checker := &fakeChecker{
			results: []registry.CheckResult{
				{Reference: "z-shared:2.0.0", CurrentTag: "2.0.0", LatestTag: "2.1.0", NewReference: "z-shared:2.1.0", Kind: semver.UpdateMinor},
				{Reference: "m-remote:1.0.0", CurrentTag: "1.0.0", LatestTag: "1.0.0", Kind: semver.UpdateNone},
			},
		}
		// Shared ID groups z-shared right after a-local at index 1, pushing m-remote to index 2.
		images := []runtime.LocalImage{
			{ID: "sha256:shared1", Reference: "a-local:dev", Tag: "dev", RepoDigests: nil},
			{ID: "sha256:other2", Reference: "m-remote:1.0.0", Tag: "1.0.0", RepoDigests: []string{"m-remote@sha256:111"}},
			{ID: "sha256:shared1", Reference: "z-shared:2.0.0", Tag: "2.0.0", RepoDigests: []string{"z-shared@sha256:222"}},
		}
		m := NewModel(context.Background(), Options{
			Runtime: &fakeRuntime{kind: runtime.KindDocker, images: images},
			Checker: checker,
			Now:     func() time.Time { return now },
		})
		m.groupByHash = true

		m, _ = drainCmd(m, m.Init())
		if m.state != stateReady {
			t.Fatalf("state = %v, want stateReady", m.state)
		}
		if m.rows[0].Image.Reference != "a-local:dev" || m.rows[1].Image.Reference != "z-shared:2.0.0" || m.rows[2].Image.Reference != "m-remote:1.0.0" {
			t.Fatalf("unexpected grouped rows order: %+v", m.rows)
		}
		if m.rows[0].Result.Kind != semver.UpdateSkipped {
			t.Errorf("rows[0] Kind = %v, want UpdateSkipped", m.rows[0].Result.Kind)
		}
		if m.rows[1].Result.Kind != semver.UpdateMinor || m.rows[1].Result.LatestTag != "2.1.0" {
			t.Errorf("rows[1] Result = %+v, want z-shared UpdateMinor 2.1.0", m.rows[1].Result)
		}
		if m.rows[2].Result.Kind != semver.UpdateNone {
			t.Errorf("rows[2] Result = %+v, want m-remote UpdateNone", m.rows[2].Result)
		}
	})
	t.Run("Podman localhost/ image with RepoDigests is skipped and excluded from scanTotal", func(t *testing.T) {
		checker := &fakeChecker{
			results: []registry.CheckResult{
				{
					Reference:  "localhost:5000/my-app:dev",
					CurrentTag: "dev",
					LatestTag:  "dev",
					Kind:       semver.UpdateNone,
				},
			},
		}
		images := []runtime.LocalImage{
			{Reference: "localhost/buoy:latest", Tag: "latest", Size: "42MB", Created: now.Add(-time.Hour).Format(time.RFC3339), RepoDigests: []string{"localhost/buoy@sha256:abc"}},
			{Reference: "localhost:5000/my-app:dev", Tag: "dev", Size: "84MB", Created: now.Add(-2 * time.Hour).Format(time.RFC3339), RepoDigests: []string{"localhost:5000/my-app@sha256:def"}},
		}

		m := NewModel(context.Background(), Options{
			Runtime: &fakeRuntime{kind: runtime.KindPodman, images: images},
			Checker: checker,
			Icons:   false,
			Now:     func() time.Time { return now },
		})

		next, cmd := m.Update(scanImagesMsg{images: images})
		m = next.(Model)

		if m.state != stateScanning {
			t.Fatalf("state = %v, want stateScanning", m.state)
		}
		if m.scanTotal != 1 {
			t.Fatalf("scanTotal = %d, want 1 (only localhost:5000 remote image)", m.scanTotal)
		}
		if len(m.rows) != 2 {
			t.Fatalf("len(rows) = %d, want 2", len(m.rows))
		}

		var localRow, remoteRow Row
		for _, r := range m.rows {
			switch r.Image.Reference {
			case "localhost/buoy:latest":
				localRow = r
			case "localhost:5000/my-app:dev":
				remoteRow = r
			}
		}

		if localRow.Checking {
			t.Errorf("Podman localhost/ row Checking = true, want false")
		}
		wantLocalRes := registry.CheckResult{
			Reference:  "localhost/buoy:latest",
			CurrentTag: "latest",
			LatestTag:  "latest",
			Kind:       semver.UpdateSkipped,
		}
		if !reflect.DeepEqual(localRow.Result, wantLocalRes) {
			t.Errorf("Podman localhost/ row Result = %+v, want %+v", localRow.Result, wantLocalRes)
		}
		if !remoteRow.Checking {
			t.Errorf("localhost:5000 row Checking = false, want true")
		}

		m, _ = drainCmd(m, cmd)
		if m.state != stateReady {
			t.Fatalf("state = %v, want stateReady", m.state)
		}
		gotInputs := checker.LastInputs()
		wantInputs := []registry.ImageInput{
			{Reference: "localhost:5000/my-app:dev", RepoDigests: []string{"localhost:5000/my-app@sha256:def"}},
		}
		if !reflect.DeepEqual(gotInputs, wantInputs) {
			t.Errorf("checker inputs = %+v, want %+v (Podman localhost/ image must be excluded)", gotInputs, wantInputs)
		}
	})
}

func TestAllLocalImagesTransitionImmediatelyToReady(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	images := []runtime.LocalImage{
		{Reference: "my-local:dev", Tag: "dev", Size: "80MB", Created: now.Add(-time.Hour).Format(time.RFC3339), RepoDigests: nil},
		{Reference: "another-local:1.0.0", Tag: "1.0.0", Size: "40MB", Created: now.Add(-2 * time.Hour).Format(time.RFC3339), RepoDigests: []string{}},
	}

	checker := &fakeChecker{}
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker, images: images},
		Checker: checker,
		Icons:   false,
		Now:     func() time.Time { return now },
	})

	m, _ = drainCmd(m, m.Init())

	if m.state != stateReady {
		t.Fatalf("state = %v, want stateReady", m.state)
	}
	if m.scanErr != nil {
		t.Fatalf("scanErr = %v, want nil", m.scanErr)
	}
	if m.scanTotal != 0 || m.scanDone != 0 {
		t.Errorf("scan progress = (%d/%d), want (0/0)", m.scanDone, m.scanTotal)
	}
	if checker.Calls() != 0 {
		t.Errorf("checker.Calls() = %d, want 0", checker.Calls())
	}
	if len(m.rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2", len(m.rows))
	}
	for i, row := range m.rows {
		if row.Checking {
			t.Errorf("row %d Checking = true, want false", i)
		}
		if row.Result.Kind != semver.UpdateSkipped {
			t.Errorf("row %d Kind = %v, want UpdateSkipped", i, row.Result.Kind)
		}
	}

	view := stripANSI(m.View().Content)
	for _, forbidden := range []string{"Checking", "Checking local images...", "0/0"} {
		if strings.Contains(view, forbidden) {
			t.Errorf("ready view unexpectedly contains %q:\n%s", forbidden, view)
		}
	}
	if !strings.Contains(view, "[r] re-scan") {
		t.Errorf("ready view missing ready footer help:\n%s", view)
	}

	// Verify all-local images succeed even when Checker is nil.
	mNilChecker := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker, images: images},
		Checker: nil,
		Now:     func() time.Time { return now },
	})
	next, cmd := mNilChecker.Update(scanImagesMsg{images: images})
	mNilChecker = next.(Model)
	if mNilChecker.state != stateReady || mNilChecker.scanErr != nil || cmd != nil {
		t.Fatalf("all-local with nil checker got state=%v err=%v cmd=%v, want stateReady, nil, nil", mNilChecker.state, mNilChecker.scanErr, cmd)
	}
}

func TestDeleteImageFlow(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	images := []runtime.LocalImage{
		{ID: "sha256:1", Reference: "alpha:1.0", Repository: "alpha", Tag: "1.0", Size: "10MB"},
		{ID: "sha256:2", Reference: "beta:2.0", Repository: "beta", Tag: "2.0", Size: "20MB"},
	}

	t.Run("confirm and delete removes row and shifts selection", func(t *testing.T) {
		rt := &fakeRuntime{kind: runtime.KindDocker, images: images}
		m := NewModel(context.Background(), Options{
			Runtime: rt,
			Checker: &fakeChecker{},
			Now:     func() time.Time { return now },
		})
		m.state = stateReady
		m.rows = []Row{
			{Image: images[0], Result: registry.CheckResult{Reference: "alpha:1.0", Kind: semver.UpdateNone}},
			{Image: images[1], Result: registry.CheckResult{Reference: "beta:2.0", Kind: semver.UpdatePatch, NewReference: "beta:2.1"}},
		}
		m.selected[1] = true
		m.cursor = 0

		// Press 'd' to open delete confirmation.
		next, _ := m.Update(keyRune('d'))
		m = next.(Model)
		if m.state != stateConfirmDelete {
			t.Fatalf("state = %v, want stateConfirmDelete", m.state)
		}
		confirmView := stripANSI(m.View().Content)
		if !strings.Contains(confirmView, "Confirm image deletion") || !strings.Contains(confirmView, "alpha:1.0 (10MB)") {
			t.Fatalf("unexpected confirm delete view:\n%s", confirmView)
		}

		// Cancel with 'n' returns to stateReady without deleting.
		next, _ = m.Update(keyRune('n'))
		m = next.(Model)
		if m.state != stateReady || len(rt.DeletedRefs()) != 0 {
			t.Fatalf("after cancel: state=%v deleted=%v, want stateReady and []", m.state, rt.DeletedRefs())
		}

		// Open confirm again and accept with 'y'.
		next, _ = m.Update(keyRune('d'))
		m = next.(Model)
		next, cmd := m.Update(keyRune('y'))
		m = next.(Model)
		if m.state != stateDeleting || cmd == nil {
			t.Fatalf("after confirm: state=%v cmd=%v, want stateDeleting and non-nil cmd", m.state, cmd)
		}
		deletingView := stripANSI(m.View().Content)
		if !strings.Contains(deletingView, "Deleting alpha:1.0...") {
			t.Fatalf("unexpected deleting view:\n%s", deletingView)
		}

		// Execute batch commands and deliver deleteResultMsg.
		var delMsg tea.Msg
		if batch, ok := cmd().(tea.BatchMsg); ok {
			for _, sub := range batch {
				if sub == nil {
					continue
				}
				if res, ok := sub().(deleteResultMsg); ok {
					delMsg = res
				}
			}
		}
		if delMsg == nil {
			t.Fatalf("expected deleteResultMsg from batch cmd")
		}
		next, _ = m.Update(delMsg)
		m = next.(Model)

		if m.state != stateReady {
			t.Fatalf("after delete: state = %v, want stateReady", m.state)
		}
		if got := rt.DeletedRefs(); len(got) != 1 || got[0] != "alpha:1.0" {
			t.Fatalf("DeletedRefs = %v, want [alpha:1.0]", got)
		}
		if len(m.rows) != 1 || m.rows[0].Image.Reference != "beta:2.0" {
			t.Fatalf("rows after delete = %+v, want [beta:2.0]", m.rows)
		}
		if !m.selected[0] || m.selected[1] {
			t.Fatalf("selected after delete = %v, want map[0:true]", m.selected)
		}
		if m.banner != "Deleted alpha:1.0." || m.bannerIsErr {
			t.Fatalf("banner = %q (err=%v), want 'Deleted alpha:1.0.' (err=false)", m.banner, m.bannerIsErr)
		}
	})

	t.Run("delete error keeps row and shows error banner", func(t *testing.T) {
		rt := &fakeRuntime{
			kind:   runtime.KindDocker,
			images: images[:1],
			deleteFn: func(context.Context, string) error {
				return errors.New("image is being used by running container")
			},
		}
		m := NewModel(context.Background(), Options{
			Runtime: rt,
			Checker: &fakeChecker{},
			Now:     func() time.Time { return now },
		})
		m.state = stateReady
		m.rows = []Row{{Image: images[0], Result: registry.CheckResult{Reference: "alpha:1.0", Kind: semver.UpdateNone}}}

		next, _ := m.Update(deleteResultMsg{rowIdx: 0, ref: "alpha:1.0", err: errors.New("in use")})
		m = next.(Model)
		if m.state != stateReady || len(m.rows) != 1 {
			t.Fatalf("state=%v len(rows)=%d, want stateReady and 1", m.state, len(m.rows))
		}
		if !m.bannerIsErr || !strings.Contains(m.banner, "Failed to delete alpha:1.0: in use") {
			t.Fatalf("banner = %q (err=%v), want failure banner", m.banner, m.bannerIsErr)
		}
	})
}

func TestViewDoesNotUseAltScreen(t *testing.T) {
	states := []struct {
		name  string
		state viewState
	}{
		{name: "scanning", state: stateScanning},
		{name: "ready", state: stateReady},
		{name: "confirm", state: stateConfirm},
		{name: "confirmDelete", state: stateConfirmDelete},
		{name: "deleting", state: stateDeleting},
		{name: "updating", state: stateUpdating},
		{name: "done", state: stateDone},
	}

	for _, tc := range states {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(context.Background(), Options{
				Runtime: &fakeRuntime{kind: runtime.KindDocker},
				Checker: &fakeChecker{},
			})
			m.state = tc.state
			m.rows = []Row{{
				Image:  runtime.LocalImage{ID: "sha256:1", Reference: "alpha:1.0", Repository: "alpha", Tag: "1.0", Size: "10MB"},
				Result: registry.CheckResult{Reference: "alpha:1.0", Kind: semver.UpdateNone},
			}}
			if v := m.View(); v.AltScreen {
				t.Fatalf("View().AltScreen = true in state %s, want false", tc.name)
			}
		})
	}
}

func TestStateDoneEnablesNormalCommands(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("help bar, selection, group toggle, and pulling remaining image after first pull", func(t *testing.T) {
		images := []runtime.LocalImage{
			{ID: "sha256:aaa", Reference: "alpha:1.0", Repository: "alpha", Tag: "1.0", Size: "10MB", RepoDigests: []string{"alpha@sha256:111"}},
			{ID: "sha256:bbb", Reference: "beta:2.0", Repository: "beta", Tag: "2.0", Size: "20MB", RepoDigests: []string{"beta@sha256:222"}},
			{ID: "sha256:aaa", Reference: "gamma:3.0", Repository: "gamma", Tag: "3.0", Size: "30MB", RepoDigests: []string{"gamma@sha256:333"}},
		}
		rt := &fakeRuntime{kind: runtime.KindDocker, images: images}
		checker := &fakeChecker{
			results: []registry.CheckResult{
				{Reference: "alpha:1.0", CurrentTag: "1.0", LatestTag: "1.1", NewReference: "alpha:1.1", Kind: semver.UpdatePatch},
				{Reference: "beta:2.0", CurrentTag: "2.0", LatestTag: "2.0", Kind: semver.UpdateNone},
				{Reference: "gamma:3.0", CurrentTag: "3.0", LatestTag: "3.1", NewReference: "gamma:3.1", Kind: semver.UpdateMinor},
			},
		}

		m := NewModel(context.Background(), Options{
			Runtime: rt,
			Checker: checker,
			Icons:   false,
			Now:     func() time.Time { return now },
		})
		m, _ = drainCmd(m, m.Init())
		if m.state != stateReady {
			t.Fatalf("state = %v, want stateReady", m.state)
		}

		// Pull only the first updatable image (alpha:1.0 at row 0).
		next, _ := m.Update(keySpecial(tea.KeyEnter))
		m = next.(Model)
		if m.state != stateConfirm {
			t.Fatalf("state = %v, want stateConfirm", m.state)
		}
		next, cmd := m.Update(keyRune('y'))
		m = next.(Model)
		m, _ = drainCmd(m, cmd)
		if m.state != stateDone {
			t.Fatalf("state = %v, want stateDone", m.state)
		}
		if m.pullStates[0].status != pullUpdated {
			t.Fatalf("pullStates[0].status = %v, want pullUpdated", m.pullStates[0].status)
		}

		// Verify done view renders full normal help bar.
		doneView := stripANSI(m.View().Content)
		for _, want := range []string{
			"[↑/↓ j/k] move",
			"[space] toggle",
			"[a] all",
			"[n] none",
			"[enter/u] pull",
			"[d] delete",
			"[g] group",
			"[r] re-scan",
			"[q] quit",
		} {
			if !strings.Contains(doneView, want) {
				t.Errorf("stateDone view missing help item %q:\n%s", want, doneView)
			}
		}
		if strings.Contains(doneView, "[r] re-check") {
			t.Errorf("stateDone view unexpectedly contains old [r] re-check help text:\n%s", doneView)
		}

		// Space on already-updated row 0 must not select it and must set the banner.
		next, _ = m.Update(keySpecial(tea.KeySpace))
		m = next.(Model)
		if m.selected[0] {
			t.Fatalf("expected already-updated row 0 not to be selectable, selected=%v", m.selected)
		}
		if m.banner != "Selected image has already been updated." || m.bannerIsErr {
			t.Fatalf("banner = %q (err=%v), want 'Selected image has already been updated.' (err=false)", m.banner, m.bannerIsErr)
		}

		// 'a' selects only the remaining updatable row (gamma:3.0 at row 2), then 'n' clears it.
		next, _ = m.Update(keyRune('a'))
		m = next.(Model)
		if m.selected[0] || m.selected[1] || !m.selected[2] {
			t.Fatalf("after 'a' in stateDone, selected = %v, want map[2:true]", m.selected)
		}
		next, _ = m.Update(keyRune('n'))
		m = next.(Model)
		if len(m.selected) != 0 {
			t.Fatalf("after 'n', selected = %v, want empty", m.selected)
		}

		// 'g' toggles group-by-hash in stateDone and preserves pullStates alignment.
		next, _ = m.Update(keyRune('g'))
		m = next.(Model)
		if !m.groupByHash {
			t.Fatalf("expected groupByHash = true after 'g' in stateDone")
		}
		wantGrouped := []string{"alpha:1.0", "gamma:3.0", "beta:2.0"}
		for i, wantRef := range wantGrouped {
			if m.rows[i].Image.Reference != wantRef {
				t.Fatalf("grouped rows[%d] = %q, want %q", i, m.rows[i].Image.Reference, wantRef)
			}
		}
		if m.pullStates[0].status != pullUpdated {
			t.Fatalf("after group toggle, pullStates[0] = %v, want pullUpdated", m.pullStates[0].status)
		}
		// Toggle back to natural order: alpha (0), beta (1), gamma (2).
		next, _ = m.Update(keyRune('g'))
		m = next.(Model)
		if m.groupByHash {
			t.Fatalf("expected groupByHash = false after second 'g'")
		}

		// Move to remaining updatable row (gamma:3.0 at row 2), select with space, and pull via 'u' + 'y'.
		next, _ = m.Update(keyRune('j'))
		m = next.(Model)
		next, _ = m.Update(keyRune('j'))
		m = next.(Model)
		if m.cursor != 2 {
			t.Fatalf("cursor = %d, want 2", m.cursor)
		}
		next, _ = m.Update(keySpecial(tea.KeySpace))
		m = next.(Model)
		if !m.selected[2] {
			t.Fatalf("expected row 2 selected after space, got %v", m.selected)
		}
		next, _ = m.Update(keyRune('u'))
		m = next.(Model)
		if m.state != stateConfirm {
			t.Fatalf("state = %v, want stateConfirm", m.state)
		}
		next, cmd = m.Update(keyRune('y'))
		m = next.(Model)
		m, _ = drainCmd(m, cmd)
		if m.state != stateDone {
			t.Fatalf("state = %v, want stateDone", m.state)
		}
		wantPulled := []string{"alpha:1.1", "gamma:3.1"}
		if got := rt.PulledRefs(); !reflect.DeepEqual(got, wantPulled) {
			t.Fatalf("PulledRefs = %v, want %v", got, wantPulled)
		}
		if m.pullStates[0].status != pullUpdated || m.pullStates[2].status != pullUpdated {
			t.Fatalf("expected both rows 0 and 2 pullUpdated, got %+v", m.pullStates)
		}
		if m.updatableCount() != 0 {
			t.Fatalf("updatableCount = %d, want 0", m.updatableCount())
		}
	})

	t.Run("delete in stateDone remaps pullStates indices", func(t *testing.T) {
		images := []runtime.LocalImage{
			{ID: "sha256:111", Reference: "alpha:1.0", Repository: "alpha", Tag: "1.0", Size: "10MB", RepoDigests: []string{"alpha@sha256:111"}},
			{ID: "sha256:222", Reference: "beta:2.0", Repository: "beta", Tag: "2.0", Size: "20MB", RepoDigests: []string{"beta@sha256:222"}},
			{ID: "sha256:333", Reference: "gamma:3.0", Repository: "gamma", Tag: "3.0", Size: "30MB", RepoDigests: []string{"gamma@sha256:333"}},
		}
		rt := &fakeRuntime{kind: runtime.KindDocker, images: images}
		checker := &fakeChecker{
			results: []registry.CheckResult{
				{Reference: "alpha:1.0", CurrentTag: "1.0", LatestTag: "1.0", Kind: semver.UpdateNone},
				{Reference: "beta:2.0", CurrentTag: "2.0", LatestTag: "2.1", NewReference: "beta:2.1", Kind: semver.UpdatePatch},
				{Reference: "gamma:3.0", CurrentTag: "3.0", LatestTag: "3.1", NewReference: "gamma:3.1", Kind: semver.UpdateMinor},
			},
		}

		m := NewModel(context.Background(), Options{
			Runtime: rt,
			Checker: checker,
			Now:     func() time.Time { return now },
		})
		m, _ = drainCmd(m, m.Init())

		// Move to row 2 (gamma:3.0) and pull it to enter stateDone with pullStates[2] = pullUpdated.
		next, _ := m.Update(keyRune('j'))
		m = next.(Model)
		next, _ = m.Update(keyRune('j'))
		m = next.(Model)
		next, _ = m.Update(keySpecial(tea.KeyEnter))
		m = next.(Model)
		next, cmd := m.Update(keyRune('y'))
		m = next.(Model)
		m, _ = drainCmd(m, cmd)
		if m.state != stateDone || m.pullStates[2].status != pullUpdated {
			t.Fatalf("setup failed: state=%v pullStates=%+v", m.state, m.pullStates)
		}

		// Move back to row 0 (alpha:1.0) and delete it via 'd' + 'y'.
		next, _ = m.Update(keyRune('k'))
		m = next.(Model)
		next, _ = m.Update(keyRune('k'))
		m = next.(Model)
		if m.cursor != 0 {
			t.Fatalf("cursor = %d, want 0", m.cursor)
		}
		next, _ = m.Update(keyRune('d'))
		m = next.(Model)
		if m.state != stateConfirmDelete {
			t.Fatalf("state = %v, want stateConfirmDelete", m.state)
		}
		next, delCmd := m.Update(keyRune('y'))
		m = next.(Model)
		if m.state != stateDeleting {
			t.Fatalf("state = %v, want stateDeleting", m.state)
		}

		var delMsg tea.Msg
		if batch, ok := delCmd().(tea.BatchMsg); ok {
			for _, sub := range batch {
				if sub == nil {
					continue
				}
				if res, ok := sub().(deleteResultMsg); ok {
					delMsg = res
				}
			}
		}
		if delMsg == nil {
			t.Fatalf("expected deleteResultMsg from batch cmd")
		}
		next, _ = m.Update(delMsg)
		m = next.(Model)

		if len(m.rows) != 2 || m.rows[0].Image.Reference != "beta:2.0" || m.rows[1].Image.Reference != "gamma:3.0" {
			t.Fatalf("rows after delete = %+v, want [beta:2.0 gamma:3.0]", m.rows)
		}
		if m.pullStates[1].status != pullUpdated {
			t.Fatalf("expected pullStates shifted to index 1, got %+v", m.pullStates)
		}
		if _, exists := m.pullStates[2]; exists {
			t.Fatalf("expected stale pullStates[2] removed after shift, got %+v", m.pullStates)
		}
		if !m.isRowUpdatable(0) || m.isRowUpdatable(1) {
			t.Fatalf("updatable flags after delete = (%v, %v), want (true, false)", m.isRowUpdatable(0), m.isRowUpdatable(1))
		}

		// Delete the updated row (gamma:3.0 at index 1) and verify its pullStates entry is dropped.
		next, _ = m.Update(keyRune('j'))
		m = next.(Model)
		next, _ = m.Update(keyRune('d'))
		m = next.(Model)
		next, delCmd2 := m.Update(keyRune('y'))
		m = next.(Model)

		var delMsg2 tea.Msg
		if batch, ok := delCmd2().(tea.BatchMsg); ok {
			for _, sub := range batch {
				if sub == nil {
					continue
				}
				if res, ok := sub().(deleteResultMsg); ok {
					delMsg2 = res
				}
			}
		}
		if delMsg2 == nil {
			t.Fatalf("expected deleteResultMsg from second batch cmd")
		}
		next, _ = m.Update(delMsg2)
		m = next.(Model)

		if len(m.rows) != 1 || m.rows[0].Image.Reference != "beta:2.0" {
			t.Fatalf("rows after second delete = %+v, want [beta:2.0]", m.rows)
		}
		if len(m.pullStates) != 0 {
			t.Fatalf("expected pullStates empty after deleting updated row, got %+v", m.pullStates)
		}
	})
}
