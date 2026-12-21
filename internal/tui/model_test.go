package tui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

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

func (f *fakeChecker) CheckAll(_ context.Context, inputs []registry.ImageInput, _ int, onResult func(registry.CheckResult)) []registry.CheckResult {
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
			if _, isTick := msg.(tea.Msg); isTick {
				if _, ok := msg.(scanStreamMsg); ok {
					queue = append(queue, nextCmd)
				} else if _, ok := msg.(scanTotalMsg); ok {
					queue = append(queue, nextCmd)
				} else if _, ok := msg.(scanProgressMsg); ok {
					queue = append(queue, nextCmd)
				} else if _, ok := msg.(pullResultMsg); ok {
					queue = append(queue, nextCmd)
				}
			}
		}
	}
	return m, seen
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

func TestSelectionAndConfirmationGate(t *testing.T) {
	rt := &fakeRuntime{
		kind: runtime.KindDocker,
		images: []runtime.LocalImage{
			{Reference: "redis:7.2.4"},
			{Reference: "nextcloud:25.0.13-apache"},
			{Reference: "nginx:1.24.0"},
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
	})

	// Run Init and drain scan stream to reach stateReady.
	m, _ = drainCmd(m, m.Init())
	if m.state != stateReady {
		t.Fatalf("state = %v, want stateReady (%v)", m.state, stateReady)
	}
	if len(m.rows) != 3 {
		t.Fatalf("len(rows) = %d, want 3", len(m.rows))
	}

	// Row 0 is UpdateNone: space should NOT select it.
	next, _ := m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if len(m.selected) != 0 {
		t.Fatalf("expected row 0 not to be selectable, got selected=%v", m.selected)
	}

	// Pressing enter on non-updatable row with 0 selected keeps stateReady and does not pull.
	next, _ = m.Update(keySpecial(tea.KeyEnter))
	m = next.(Model)
	if m.state != stateReady {
		t.Fatalf("expected stateReady when no updatable target, got %v", m.state)
	}

	// Select all updatable rows with 'a'.
	next, _ = m.Update(keyRune('a'))
	m = next.(Model)
	if !m.selected[1] || !m.selected[2] || m.selected[0] {
		t.Fatalf("unexpected selection after 'a': %v", m.selected)
	}

	// Deselect all with 'n'.
	next, _ = m.Update(keyRune('n'))
	m = next.(Model)
	if len(m.selected) != 0 {
		t.Fatalf("expected empty selection after 'n', got %v", m.selected)
	}

	// Move down to row 1 (nextcloud) and press enter without selecting -> targets row 1 in stateConfirm.
	next, _ = m.Update(keyRune('j'))
	m = next.(Model)
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.cursor)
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

	// Toggle row 1 and row 2 with space, enter confirm, then cancel with 'n'.
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	next, _ = m.Update(keySpecial(tea.KeyDown))
	m = next.(Model)
	next, _ = m.Update(keySpecial(tea.KeySpace))
	m = next.(Model)
	if !m.selected[1] || !m.selected[2] {
		t.Fatalf("expected rows 1 and 2 selected, got %v", m.selected)
	}

	next, _ = m.Update(keyRune('u'))
	m = next.(Model)
	if m.state != stateConfirm {
		t.Fatalf("state = %v, want stateConfirm", m.state)
	}
	confirmView := m.View().Content
	if !strings.Contains(confirmView, "Pull 2 image(s)? [y/N]") {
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
			{Reference: "app:1.0.0"},
			{Reference: "db:2.0.0"},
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
	results := []registry.CheckResult{
		{
			Reference:    "nextcloud:25.0.13-apache",
			CurrentTag:   "25.0.13-apache",
			LatestTag:    "31.0.0-apache",
			NewReference: "nextcloud:31.0.0-apache",
			Kind:         semver.UpdateMajor,
		},
		{
			Reference:     "alpine:latest",
			CurrentTag:    "latest",
			LatestTag:     "latest",
			CurrentDigest: "sha256:11111119999",
			RemoteDigest:  "sha256:22222229999",
			Kind:          semver.UpdateDigest,
		},
		{
			Reference:  "redis:7.2.4",
			CurrentTag: "7.2.4",
			LatestTag:  "7.2.4",
			Kind:       semver.UpdateNone,
		},
	}

	out := RenderTable(results, true)
	for _, want := range []string{"IMAGE", "CURRENT", "LATEST", "STATUS", "nextcloud", "31.0.0-apache", "latest (1111111)", "latest (2222222)", "Up to date", "╭", "╯"} {
		if !strings.Contains(out, want) {
			t.Errorf("RenderTable output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "TIME") {
		t.Errorf("RenderTable output unexpectedly contains TIME column:\n%s", out)
	}

	outNoIcons := RenderTable(results, false)
	if strings.Contains(outNoIcons, glyphUpdate) || strings.Contains(outNoIcons, glyphUpToDate) {
		t.Errorf("RenderTable(icons=false) unexpectedly contains glyphs:\n%s", outNoIcons)
	}
}
