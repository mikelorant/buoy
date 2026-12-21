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

	tea "charm.land/bubbletea/v2"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
	"github.com/mikelorant/buoy/internal/semver"
)

type fakeRuntime struct {
	kind   runtime.RuntimeKind
	images []runtime.LocalImage
	listFn func(ctx context.Context) ([]runtime.LocalImage, error)
	pullFn func(ctx context.Context, ref string) error

	mu     sync.Mutex
	pulled []string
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

func (f *fakeRuntime) PullImageWithProgress(ctx context.Context, ref string, _ func(runtime.PullProgress)) error {
	return f.PullImage(ctx, ref)
}

func (f *fakeRuntime) RecreateContainer(context.Context, runtime.ContainerInfo, string) error {
	return nil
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
}

func (f *fakeChecker) CheckAll(_ context.Context, _ []registry.ImageInput, _ int, onResult func(registry.CheckResult)) []registry.CheckResult {
	for _, res := range f.results {
		if onResult != nil {
			onResult(res)
		}
	}
	return f.results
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
			// Stop re-enqueuing spinner ticks infinitely.
			switch msg.(type) {
			case scanImagesMsg, scanStreamMsg, scanProgressMsg, pullResultMsg:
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
		{semver.UpdateDigest, glyphUpdate, "New digest", true},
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
		if !strings.Contains(withIcons, tc.wantGlyph) || !strings.Contains(withIcons, tc.wantLabel) {
			t.Errorf("FormatStatus(%v, true) = %q, want glyph %q and label %q", tc.kind, withIcons, tc.wantGlyph, tc.wantLabel)
		}

		noIcons := FormatStatus(tc.kind, false)
		if strings.Contains(noIcons, tc.wantGlyph) || !strings.Contains(noIcons, tc.wantLabel) {
			t.Errorf("FormatStatus(%v, false) = %q, want no glyph and label %q", tc.kind, noIcons, tc.wantLabel)
		}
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
	if got := FormatCurrent(semverRes); got != "25.0.13-apache" {
		t.Errorf("FormatCurrent = %q, want %q", got, "25.0.13-apache")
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
	if got := FormatCurrent(digestRes); got != "latest (abc1234)" {
		t.Errorf("FormatCurrent(digest) = %q, want %q", got, "latest (abc1234)")
	}
	if got := FormatLatest(digestRes); got != "latest (def5678)" {
		t.Errorf("FormatLatest(digest) = %q, want %q", got, "latest (def5678)")
	}

	upToDate := registry.CheckResult{
		Reference:  "redis:7.2.4",
		CurrentTag: "7.2.4",
		LatestTag:  "7.2.4",
		Kind:       semver.UpdateNone,
	}
	if got := FormatLatest(upToDate); got != "-" {
		t.Errorf("FormatLatest(upToDate) = %q, want %q", got, "-")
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

	// Step 1: scanImagesMsg arrives with unsorted images -> sorted and pre-populated with Checking: true.
	next, _ := m.Update(scanImagesMsg{
		images: []runtime.LocalImage{
			{Reference: "app:10", Tag: "10", Size: "200MB", Created: now.Add(-5 * time.Hour).Format(time.RFC3339)},
			{Reference: "app:2", Tag: "2", Size: "120MB", Created: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339)},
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
	for _, want := range []string{"IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS", "120MB", "2 days ago", "200MB", "5 hours ago", "Checking..."} {
		if !strings.Contains(scanView, want) {
			t.Errorf("scanning view missing %q:\n%s", want, scanView)
		}
	}
	assertHeaderOrder(t, scanView, []string{"IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS"})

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
}

func TestSelectionAndConfirmationGate(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	rt := &fakeRuntime{
		kind: runtime.KindDocker,
		images: []runtime.LocalImage{
			{Reference: "redis:7.2.4", Tag: "7.2.4", Size: "130MB", Created: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
			{Reference: "nextcloud:25.0.13-apache", Tag: "25.0.13-apache", Size: "1.1GB", Created: now.Add(-3 * 24 * time.Hour).Format(time.RFC3339)},
			{Reference: "nginx:1.24.0", Tag: "1.24.0", Size: "187MB", Created: now.Add(-6 * time.Hour).Format(time.RFC3339)},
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
			{Reference: "app:1.0.0", Tag: "1.0.0"},
			{Reference: "db:2.0.0", Tag: "2.0.0"},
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

func TestDetailPanelContents(t *testing.T) {
	m := NewModel(context.Background(), Options{
		Runtime: &fakeRuntime{kind: runtime.KindDocker},
		Checker: &fakeChecker{},
		Icons:   false,
	})
	m.state = stateReady
	m.rows = []Row{
		{Result: registry.CheckResult{
			Reference:     "nextcloud:25.0.13-apache",
			CurrentTag:    "25.0.13-apache",
			LatestTag:     "31.0.0-apache",
			NewReference:  "nextcloud:31.0.0-apache",
			CurrentDigest: "sha256:abc12340000",
			RemoteDigest:  "sha256:def56780000",
			Kind:          semver.UpdateMajor,
		}},
		{Result: registry.CheckResult{
			Reference: "broken:1.0.0",
			Kind:      semver.UpdateError,
			Err:       errors.New("401 unauthorized"),
		}},
	}

	view0 := m.View().Content
	if !strings.Contains(view0, "What will change") ||
		!strings.Contains(view0, "nextcloud:25.0.13-apache -> nextcloud:31.0.0-apache") ||
		!strings.Contains(view0, "sha256:abc1234 -> sha256:def5678") {
		t.Fatalf("detail panel missing expected upgrade info:\n%s", view0)
	}

	next, _ := m.Update(keyRune('j'))
	m = next.(Model)
	view1 := m.View().Content
	if !strings.Contains(view1, "401 unauthorized") {
		t.Fatalf("detail panel missing error reason:\n%s", view1)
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
	for _, want := range []string{"IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS", "nextcloud", "31.0.0-apache", "1.1GB", "45 minutes ago", "130MB", "2 weeks ago", "latest (1111111)", "latest (2222222)", "Up to date", "╭", "╯"} {
		if !strings.Contains(out, want) {
			t.Errorf("RenderTableAt output missing %q:\n%s", want, out)
		}
	}
	assertHeaderOrder(t, out, []string{"IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS"})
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
	if strings.Contains(outNoIcons, glyphUpdate) || strings.Contains(outNoIcons, glyphUpToDate) {
		t.Errorf("RenderTable(icons=false) unexpectedly contains glyphs:\n%s", outNoIcons)
	}
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func stripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

func tableHeaderAndDataRows(rendered string) (header []string, data [][]string) {
	for _, rawLine := range strings.Split(stripANSI(rendered), "\n") {
		if !strings.HasPrefix(rawLine, "│") || !strings.HasSuffix(rawLine, "│") {
			continue
		}
		trimmed := strings.TrimPrefix(rawLine, "│")
		trimmed = strings.TrimSuffix(trimmed, "│")
		cells := strings.Split(trimmed, "│")
		if header == nil {
			header = cells
		} else {
			data = append(data, cells)
		}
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

	// Non-interactive table: IMAGE | SIZE | AGE | CURRENT | LATEST | STATUS, SIZE is column 1.
	rendered := RenderTableAt(entries, false, now)
	assertHeaderOrder(t, rendered, []string{"IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS"})
	// Naturally sorted: alpine, nextcloud, nginx, scratch.
	assertColumnRightAligned(t, rendered, 1, []string{"8.66MB", "1.54GB", "214MB", "-"})

	// Interactive table: "" | IMAGE | SIZE | AGE | CURRENT | LATEST | STATUS, SIZE is column 2.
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
	assertHeaderOrder(t, interactive, []string{"IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS"})
	assertColumnRightAligned(t, interactive, 2, []string{"8.66MB", "1.54GB", "214MB", "-"})

	// Interactive table with explicit terminal width should keep SIZE right-aligned.
	m.width = 120
	interactiveWide := m.renderInteractiveTable(true)
	assertColumnRightAligned(t, interactiveWide, 2, []string{"8.66MB", "1.54GB", "214MB", "-"})
}
