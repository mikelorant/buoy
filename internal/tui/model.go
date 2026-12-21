package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
	"github.com/mikelorant/buoy/internal/semver"
)

const defaultConcurrency = 6

// ImageChecker checks container images for available updates.
type ImageChecker interface {
	CheckAll(ctx context.Context, inputs []registry.ImageInput, concurrency int, onResult func(registry.CheckResult)) []registry.CheckResult
}

// ImagesToInputs converts local runtime images into registry check inputs.
func ImagesToInputs(images []runtime.LocalImage) []registry.ImageInput {
	inputs := make([]registry.ImageInput, len(images))
	for i, img := range images {
		inputs[i] = registry.ImageInput{
			Reference:   img.Reference,
			RepoDigests: img.RepoDigests,
		}
	}
	return inputs
}

type viewState int

const (
	stateScanning viewState = iota
	stateReady
	stateConfirm
	stateUpdating
	stateDone
)

type pullStatus int

const (
	pullPending pullStatus = iota
	pullPulling
	pullUpdated
	pullFailed
)

type pullState struct {
	status pullStatus
	err    error
}

// Row represents a single image row in the interactive table.
type Row struct {
	Image    runtime.LocalImage
	Result   registry.CheckResult
	Checking bool
}

// CheckEntry pairs a local image with its check result for table rendering.
type CheckEntry struct {
	Image  runtime.LocalImage
	Result registry.CheckResult
}

// Options configures the interactive TUI model.
type Options struct {
	Runtime     runtime.Runtime
	Checker     ImageChecker
	Icons       bool
	Concurrency int
	Now         func() time.Time
}

// Messages used by the Bubble Tea update loop.
type (
	scanImagesMsg struct {
		gen    int
		images []runtime.LocalImage
		err    error
	}
	scanStreamMsg struct {
		gen    int
		events <-chan tea.Msg
	}
	scanProgressMsg struct {
		gen    int
		index  int
		result registry.CheckResult
	}
	scanDoneMsg struct {
		gen     int
		results []registry.CheckResult
	}

	pullResultMsg struct {
		pos    int
		rowIdx int
		err    error
	}
)

// Model implements tea.Model for the buoy interactive TUI.
type Model struct {
	ctx         context.Context
	runtime     runtime.Runtime
	checker     ImageChecker
	icons       bool
	concurrency int
	nowFn       func() time.Time

	state   viewState
	spinner spinner.Model

	scanGen    int
	scanEvents <-chan tea.Msg
	scanDone   int
	scanTotal  int
	scanErr    error

	rows     []Row
	cursor   int
	selected map[int]bool

	confirmTargets []int
	pullStates     map[int]pullState
	pullPos        int

	banner      string
	bannerIsErr bool

	width  int
	height int
}

// NewModel creates a new buoy TUI model ready to scan local images.
func NewModel(ctx context.Context, opts Options) Model {
	if ctx == nil {
		ctx = context.Background()
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = defaultConcurrency
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sp := spinner.New(
		spinner.WithSpinner(spinner.Dot),
		spinner.WithStyle(lipgloss.NewStyle().Foreground(colorCyan)),
	)
	return Model{
		ctx:         ctx,
		runtime:     opts.Runtime,
		checker:     opts.Checker,
		icons:       opts.Icons,
		concurrency: concurrency,
		nowFn:       nowFn,
		state:       stateScanning,
		spinner:     sp,
		selected:    make(map[int]bool),
		pullStates:  make(map[int]pullState),
	}
}

func (m Model) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// Init starts the spinner and launches the initial image listing.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, m.listImagesCmd())
}

// Update handles Bubble Tea messages and transitions state.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case spinner.TickMsg:
		if m.state == stateScanning || m.state == stateUpdating {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			return m, cmd
		}
		return m, nil

	case scanImagesMsg:
		if msg.gen != m.scanGen {
			return m, nil
		}
		if msg.err != nil {
			m.scanEvents = nil
			m.scanErr = msg.err
			m.rows = nil
			m.state = stateReady
			return m, nil
		}

		images := append([]runtime.LocalImage(nil), msg.images...)
		SortImages(images)

		m.scanErr = nil
		m.scanDone = 0
		m.scanTotal = len(images)
		m.cursor = 0
		m.selected = make(map[int]bool)
		m.pullStates = make(map[int]pullState)
		m.confirmTargets = nil
		m.rows = make([]Row, len(images))
		for i, img := range images {
			m.rows[i] = Row{
				Image: img,
				Result: registry.CheckResult{
					Reference:  img.Reference,
					CurrentTag: img.Tag,
				},
				Checking: true,
			}
		}

		if len(images) == 0 {
			m.state = stateReady
			return m, nil
		}
		if m.checker == nil {
			m.scanEvents = nil
			m.scanErr = fmt.Errorf("no registry checker configured")
			m.rows = nil
			m.state = stateReady
			return m, nil
		}
		return m, m.startCheckCmd(images)

	case scanStreamMsg:
		if msg.gen != m.scanGen {
			return m, nil
		}
		m.scanEvents = msg.events
		return m, waitForScanEventCmd(m.scanEvents)

	case scanProgressMsg:
		if msg.gen != m.scanGen {
			return m, nil
		}
		m.scanDone++
		if msg.index >= 0 && msg.index < len(m.rows) {
			m.rows[msg.index].Checking = false
			m.rows[msg.index].Result = msg.result
		}
		return m, waitForScanEventCmd(m.scanEvents)

	case scanDoneMsg:
		if msg.gen != m.scanGen {
			return m, nil
		}
		m.scanEvents = nil
		if len(msg.results) > 0 {
			byRef := make(map[string][]registry.CheckResult, len(msg.results))
			for _, res := range msg.results {
				byRef[res.Reference] = append(byRef[res.Reference], res)
			}
			for i := range m.rows {
				if !m.rows[i].Checking {
					continue
				}
				if i < len(msg.results) && msg.results[i].Reference == m.rows[i].Image.Reference {
					m.rows[i].Result = msg.results[i]
					m.rows[i].Checking = false
					continue
				}
				if q := byRef[m.rows[i].Image.Reference]; len(q) > 0 {
					m.rows[i].Result = q[0]
					byRef[m.rows[i].Image.Reference] = q[1:]
				}
				m.rows[i].Checking = false
			}
		}
		if !m.hasCheckingRows() {
			m.state = stateReady
		}
		return m, nil

	case pullResultMsg:
		if msg.err != nil {
			m.pullStates[msg.rowIdx] = pullState{status: pullFailed, err: msg.err}
		} else {
			m.pullStates[msg.rowIdx] = pullState{status: pullUpdated}
			delete(m.selected, msg.rowIdx)
		}

		nextPos := msg.pos + 1
		m.pullPos = nextPos
		if nextPos < len(m.confirmTargets) {
			nextIdx := m.confirmTargets[nextPos]
			m.pullStates[nextIdx] = pullState{status: pullPulling}
			return m, m.pullNextCmd(nextPos)
		}

		m.state = stateDone
		updatedCount, failedCount := m.pullSummary()
		if failedCount > 0 {
			m.banner = fmt.Sprintf("Updated %d image(s), %d failed.", updatedCount, failedCount)
			m.bannerIsErr = true
		} else {
			m.banner = fmt.Sprintf("Updated %d image(s).", updatedCount)
			m.bannerIsErr = false
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, tea.Quit
	}

	switch m.state {
	case stateScanning:
		if key == "q" {
			return m, tea.Quit
		}
		m.handleSelectionKey(key)
		return m, nil

	case stateReady:
		if key == "q" {
			return m, tea.Quit
		}
		if m.handleSelectionKey(key) {
			return m, nil
		}
		switch key {
		case "enter", "u":
			targets := m.resolveTargets()
			if len(targets) == 0 {
				if m.updatableCount() == 0 {
					m.banner = "No updates available."
				} else {
					m.banner = "Select an updatable image with space, or move cursor to an updatable row."
				}
				m.bannerIsErr = false
				return m, nil
			}
			m.confirmTargets = targets
			m.banner = ""
			m.state = stateConfirm
		case "r":
			return m.restartScan()
		}
		return m, nil

	case stateConfirm:
		switch key {
		case "y", "Y", "enter":
			if len(m.confirmTargets) == 0 {
				m.state = stateReady
				return m, nil
			}
			m.pullStates = make(map[int]pullState, len(m.confirmTargets))
			for i, idx := range m.confirmTargets {
				if i == 0 {
					m.pullStates[idx] = pullState{status: pullPulling}
				} else {
					m.pullStates[idx] = pullState{status: pullPending}
				}
			}
			m.pullPos = 0
			m.state = stateUpdating
			return m, tea.Batch(m.spinner.Tick, m.pullNextCmd(0))
		case "n", "N", "esc":
			m.confirmTargets = nil
			m.state = stateReady
		case "q":
			return m, tea.Quit
		}
		return m, nil

	case stateUpdating:
		// Ignore quit/navigation while pulling unless ctrl+c (handled above).
		return m, nil

	case stateDone:
		switch key {
		case "q":
			return m, tea.Quit
		case "r":
			return m.restartScan()
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.rows)-1 {
				m.cursor++
			}
		}
		return m, nil
	}

	return m, nil
}

func (m *Model) handleSelectionKey(key string) bool {
	switch key {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
		m.banner = ""
		return true
	case "down", "j":
		if m.cursor < len(m.rows)-1 {
			m.cursor++
		}
		m.banner = ""
		return true
	case "space", " ":
		if m.cursor >= 0 && m.cursor < len(m.rows) {
			row := m.rows[m.cursor]
			if row.Checking {
				m.banner = "Selected image is still being checked."
				m.bannerIsErr = false
			} else if IsUpdatable(row.Result.Kind) {
				if m.selected[m.cursor] {
					delete(m.selected, m.cursor)
				} else {
					m.selected[m.cursor] = true
				}
				m.banner = ""
			} else {
				m.banner = "Selected image has no available update."
				m.bannerIsErr = false
			}
		}
		return true
	case "a":
		count := 0
		for i, row := range m.rows {
			if !row.Checking && IsUpdatable(row.Result.Kind) {
				m.selected[i] = true
				count++
			}
		}
		if count == 0 {
			m.banner = "No updates available to select."
			m.bannerIsErr = false
		} else {
			m.banner = ""
		}
		return true
	case "n":
		m.selected = make(map[int]bool)
		m.banner = ""
		return true
	default:
		return false
	}
}

func (m Model) restartScan() (Model, tea.Cmd) {
	m.scanGen++
	m.scanEvents = nil
	m.state = stateScanning
	m.scanDone = 0
	m.scanTotal = 0
	m.scanErr = nil
	m.rows = nil
	m.cursor = 0
	m.selected = make(map[int]bool)
	m.confirmTargets = nil
	m.pullStates = make(map[int]pullState)
	m.banner = ""
	m.bannerIsErr = false
	return m, tea.Batch(m.spinner.Tick, m.listImagesCmd())
}

func (m Model) hasCheckingRows() bool {
	for _, row := range m.rows {
		if row.Checking {
			return true
		}
	}
	return false
}

func (m Model) resolveTargets() []int {
	if len(m.selected) > 0 {
		var targets []int
		for i := range m.rows {
			if !m.rows[i].Checking && m.selected[i] && IsUpdatable(m.rows[i].Result.Kind) {
				targets = append(targets, i)
			}
		}
		return targets
	}
	if m.cursor >= 0 && m.cursor < len(m.rows) && !m.rows[m.cursor].Checking && IsUpdatable(m.rows[m.cursor].Result.Kind) {
		return []int{m.cursor}
	}
	return nil
}

func (m Model) updatableCount() int {
	count := 0
	for _, row := range m.rows {
		if !row.Checking && IsUpdatable(row.Result.Kind) {
			count++
		}
	}
	return count
}

func (m Model) pullSummary() (updated, failed int) {
	for _, idx := range m.confirmTargets {
		switch m.pullStates[idx].status {
		case pullUpdated:
			updated++
		case pullFailed:
			failed++
		}
	}
	return updated, failed
}

func (m Model) listImagesCmd() tea.Cmd {
	rt := m.runtime
	ctx := m.ctx
	gen := m.scanGen

	return func() tea.Msg {
		if rt == nil {
			return scanImagesMsg{gen: gen, err: fmt.Errorf("no container runtime configured")}
		}
		images, err := rt.ListImages(ctx)
		return scanImagesMsg{gen: gen, images: images, err: err}
	}
}

func (m Model) startCheckCmd(images []runtime.LocalImage) tea.Cmd {
	checker := m.checker
	ctx := m.ctx
	concurrency := m.concurrency
	gen := m.scanGen

	return func() tea.Msg {
		ch := make(chan tea.Msg, max(16, len(images)+1))
		go func() {
			defer close(ch)
			indicesByRef := make(map[string][]int, len(images))
			for i, img := range images {
				indicesByRef[img.Reference] = append(indicesByRef[img.Reference], i)
			}
			var mu sync.Mutex

			inputs := ImagesToInputs(images)
			results := checker.CheckAll(ctx, inputs, concurrency, func(res registry.CheckResult) {
				mu.Lock()
				queue := indicesByRef[res.Reference]
				idx := -1
				if len(queue) > 0 {
					idx = queue[0]
					indicesByRef[res.Reference] = queue[1:]
				}
				mu.Unlock()
				if idx >= 0 {
					ch <- scanProgressMsg{gen: gen, index: idx, result: res}
				}
			})
			ch <- scanDoneMsg{gen: gen, results: results}
		}()
		return scanStreamMsg{gen: gen, events: ch}
	}
}

func waitForScanEventCmd(ch <-chan tea.Msg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func (m Model) pullNextCmd(pos int) tea.Cmd {
	idx := m.confirmTargets[pos]
	newRef := m.rows[idx].Result.NewReference
	rt := m.runtime
	ctx := m.ctx

	return func() tea.Msg {
		err := rt.PullImage(ctx, newRef)
		return pullResultMsg{pos: pos, rowIdx: idx, err: err}
	}
}

// View renders the interactive TUI.
func (m Model) View() tea.View {
	var b strings.Builder

	b.WriteString(m.renderHeader())
	b.WriteString("\n\n")

	switch m.state {
	case stateScanning:
		b.WriteString(m.renderScanning())
	case stateReady:
		b.WriteString(m.renderReady())
	case stateConfirm:
		b.WriteString(m.renderConfirm())
	case stateUpdating, stateDone:
		b.WriteString(m.renderUpdatingOrDone())
	}

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

func (m Model) renderHeader() string {
	rtKind := "unknown"
	if m.runtime != nil {
		rtKind = string(m.runtime.Kind())
	}
	title := styleTitle.Render("buoy")
	meta := styleSubtitle.Render(fmt.Sprintf(" · %s · %d images · %d updates available",
		rtKind, len(m.rows), m.updatableCount()))
	return title + meta
}

func (m Model) renderScanning() string {
	var b strings.Builder
	progress := fmt.Sprintf("Checking local images... (%d/%d)", m.scanDone, m.scanTotal)
	b.WriteString(fmt.Sprintf("%s %s\n", m.spinner.View(), progress))
	if len(m.rows) > 0 {
		b.WriteString("\n")
		b.WriteString(m.renderInteractiveTable(true))
		b.WriteString("\n\n")
		b.WriteString(m.renderDetailPanel())
		if m.banner != "" {
			b.WriteString("\n\n")
			b.WriteString(styleBannerWarn.Render(m.banner))
		}
		b.WriteString("\n\n")
		b.WriteString(styleHelp.Render("[↑/↓ j/k] move  [space] toggle  [a] all  [n] none  [q] quit"))
		return b.String()
	}
	b.WriteString("\n")
	b.WriteString(styleHelp.Render("[q] quit"))
	return b.String()
}

func (m Model) renderReady() string {
	var b strings.Builder

	if m.scanErr != nil {
		b.WriteString(styleBannerError.Render(fmt.Sprintf("Error listing images: %v", m.scanErr)))
		b.WriteString("\n\n")
		b.WriteString(styleHelp.Render("[r] retry  [q] quit"))
		return b.String()
	}

	if len(m.rows) == 0 {
		b.WriteString(styleSubtitle.Render("No tagged local images found."))
		b.WriteString("\n\n")
		b.WriteString(styleHelp.Render("[r] re-scan  [q] quit"))
		return b.String()
	}

	b.WriteString(m.renderInteractiveTable(true))
	b.WriteString("\n\n")
	b.WriteString(m.renderDetailPanel())

	if m.banner != "" {
		b.WriteString("\n\n")
		if m.bannerIsErr {
			b.WriteString(styleBannerError.Render(m.banner))
		} else {
			b.WriteString(styleBannerWarn.Render(m.banner))
		}
	}

	b.WriteString("\n\n")
	b.WriteString(styleHelp.Render("[↑/↓ j/k] move  [space] toggle  [a] all  [n] none  [enter/u] pull  [r] re-scan  [q] quit"))
	return b.String()
}

func (m Model) renderConfirm() string {
	var b strings.Builder
	b.WriteString(styleHeader.Render("Confirm image updates"))
	b.WriteString("\n\n")

	for _, idx := range m.confirmTargets {
		res := m.rows[idx].Result
		b.WriteString(fmt.Sprintf("  • %s -> %s", res.Reference, res.NewReference))
		if res.Kind == semver.UpdateDigest && res.CurrentDigest != "" && res.RemoteDigest != "" {
			b.WriteString(fmt.Sprintf(" (sha256:%s -> sha256:%s)",
				ShortDigest(res.CurrentDigest), ShortDigest(res.RemoteDigest)))
		}
		b.WriteString("\n")
	}

	b.WriteString("\n")
	b.WriteString(styleBannerWarn.Render(fmt.Sprintf("Pull %d image(s)? [y/enter]", len(m.confirmTargets))))

	var out strings.Builder
	out.WriteString(styleConfirmBox.Render(b.String()))
	out.WriteString("\n\n")
	out.WriteString(styleHelp.Render("[y/enter] confirm pull  [n/esc] cancel  [q] quit"))
	return out.String()
}

func (m Model) renderUpdatingOrDone() string {
	var b strings.Builder
	b.WriteString(m.renderInteractiveTable(true))

	if m.state == stateUpdating {
		b.WriteString("\n\n")
		b.WriteString(styleBannerInfo.Render(fmt.Sprintf("%s Pulling images (%d/%d)...",
			m.spinner.View(), m.pullPos+1, len(m.confirmTargets))))
		b.WriteString("\n\n")
		b.WriteString(styleHelp.Render("[ctrl+c] abort"))
		return b.String()
	}

	if m.banner != "" {
		b.WriteString("\n\n")
		if m.bannerIsErr {
			b.WriteString(styleBannerError.Render(m.banner))
		} else {
			b.WriteString(styleBannerSuccess.Render(m.banner))
		}
	}

	b.WriteString("\n\n")
	b.WriteString(styleHelp.Render("[↑/↓ j/k] move  [r] re-check  [q] quit"))
	return b.String()
}

func (m Model) renderInteractiveTable(showCursor bool) string {
	now := m.now()
	rows := make([][]string, len(m.rows))
	for i, row := range m.rows {
		res := row.Result
		ref := res.Reference
		if ref == "" {
			ref = row.Image.Reference
		}
		updatable := !row.Checking && IsUpdatable(res.Kind)

		prefix := "  "
		if showCursor && i == m.cursor {
			prefix = "> "
		}
		checkCol := prefix + FormatCheckbox(updatable, m.selected[i])

		latestCol := FormatLatest(res)
		statusCol := FormatStatus(res.Kind, m.icons)
		if row.Checking {
			latestCol = "-"
			statusCol = styleStatusGray.Render(m.spinner.View() + " Checking...")
		} else if ps, ok := m.pullStates[i]; ok {
			statusCol = m.formatPullStatus(ps)
		}

		rows[i] = []string{
			checkCol,
			ImageName(ref),
			FormatSize(row.Image.Size),
			FormatAge(row.Image.Created, now),
			FormatCurrent(res),
			latestCol,
			statusCol,
		}
	}

	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(styleTableBorder).
		Headers("", "IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				if col == 2 {
					return styleTableHeader.Align(lipgloss.Right)
				}
				return styleTableHeader
			}
			style := styleTableCell
			if showCursor && row == m.cursor {
				style = style.Inherit(styleCursorRow)
			}
			if col == 2 {
				style = style.Align(lipgloss.Right)
			}
			return style
		})

	if m.width > 0 {
		t.Width(m.width)
	}

	return t.Render()
}

func (m Model) formatPullStatus(ps pullState) string {
	switch ps.status {
	case pullPending:
		return styleStatusGray.Render("Pending")
	case pullPulling:
		return styleBannerInfo.Render(m.spinner.View() + " Pulling...")
	case pullUpdated:
		return styleBannerSuccess.Render("Updated")
	case pullFailed:
		return styleBannerError.Render(fmt.Sprintf("Failed: %v", ps.err))
	default:
		return ""
	}
}

func (m Model) renderDetailPanel() string {
	if m.cursor < 0 || m.cursor >= len(m.rows) {
		return ""
	}
	row := m.rows[m.cursor]
	res := row.Result
	ref := res.Reference
	if ref == "" {
		ref = row.Image.Reference
	}

	var lines []string
	lines = append(lines, styleHeader.Render("What will change"))

	if row.Checking {
		lines = append(lines, fmt.Sprintf("Checking %s against remote registry...", ref))
		return styleBox.Render(strings.Join(lines, "\n"))
	}

	switch res.Kind {
	case semver.UpdatePatch, semver.UpdateMinor, semver.UpdateMajor:
		lines = append(lines, fmt.Sprintf("Pull:   %s -> %s", res.Reference, res.NewReference))
		if res.CurrentDigest != "" && res.RemoteDigest != "" {
			lines = append(lines, fmt.Sprintf("Digest: sha256:%s -> sha256:%s",
				ShortDigest(res.CurrentDigest), ShortDigest(res.RemoteDigest)))
		} else if res.RemoteDigest != "" {
			lines = append(lines, fmt.Sprintf("Digest: sha256:%s", ShortDigest(res.RemoteDigest)))
		}
	case semver.UpdateDigest:
		lines = append(lines, fmt.Sprintf("Pull:   %s -> %s", res.Reference, res.NewReference))
		lines = append(lines, fmt.Sprintf("Digest: sha256:%s -> sha256:%s",
			ShortDigest(res.CurrentDigest), ShortDigest(res.RemoteDigest)))
	case semver.UpdateNone:
		lines = append(lines, fmt.Sprintf("No update available (%s is up to date).", res.Reference))
		if res.CurrentDigest != "" {
			lines = append(lines, fmt.Sprintf("Digest: sha256:%s", ShortDigest(res.CurrentDigest)))
		}
	case semver.UpdateSkipped:
		reason := "no local digest available to compare"
		if strings.Contains(res.Reference, "@") {
			reason = "reference is pinned to a digest"
		}
		lines = append(lines, fmt.Sprintf("Skipped: %s (%s)", res.Reference, reason))
	case semver.UpdateError:
		errText := "unknown error"
		if res.Err != nil {
			errText = res.Err.Error()
		}
		lines = append(lines, fmt.Sprintf("Error:  %s", errText))
	}

	return styleBox.Render(strings.Join(lines, "\n"))
}

// RenderTable renders a non-interactive rounded-border table of check entries.
func RenderTable(entries []CheckEntry, icons bool) string {
	return RenderTableAt(entries, icons, time.Now())
}

// RenderTableAt renders a non-interactive rounded-border table of check entries
// using now for relative age formatting.
func RenderTableAt(entries []CheckEntry, icons bool, now time.Time) string {
	sorted := append([]CheckEntry(nil), entries...)
	SortEntries(sorted)

	rows := make([][]string, len(sorted))
	for i, entry := range sorted {
		res := entry.Result
		ref := res.Reference
		if ref == "" {
			ref = entry.Image.Reference
		}
		rows[i] = []string{
			ImageName(ref),
			FormatSize(entry.Image.Size),
			FormatAge(entry.Image.Created, now),
			FormatCurrent(res),
			FormatLatest(res),
			FormatStatus(res.Kind, icons),
		}
	}

	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(styleTableBorder).
		Headers("IMAGE", "SIZE", "AGE", "CURRENT", "LATEST", "STATUS").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				if col == 1 {
					return styleTableHeader.Align(lipgloss.Right)
				}
				return styleTableHeader
			}
			if col == 1 {
				return styleTableCell.Align(lipgloss.Right)
			}
			return styleTableCell
		})

	return t.Render()
}
