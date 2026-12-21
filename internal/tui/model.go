package tui

import (
	"context"
	"fmt"
	"strings"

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

// Row represents a single checked image row in the interactive table.
type Row struct {
	Result registry.CheckResult
}

// Options configures the interactive TUI model.
type Options struct {
	Runtime     runtime.Runtime
	Checker     ImageChecker
	Icons       bool
	Concurrency int
}

// Messages used by the Bubble Tea update loop.
type (
	scanStreamMsg   struct{ events <-chan tea.Msg }
	scanTotalMsg    struct{ total int }
	scanProgressMsg struct{ result registry.CheckResult }
	scanDoneMsg     struct{ results []registry.CheckResult }
	scanErrorMsg    struct{ err error }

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

	state   viewState
	spinner spinner.Model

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
		state:       stateScanning,
		spinner:     sp,
		selected:    make(map[int]bool),
		pullStates:  make(map[int]pullState),
	}
}

// Init starts the spinner and launches the initial image scan.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, m.startScanCmd())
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

	case scanStreamMsg:
		m.scanEvents = msg.events
		return m, waitForScanEventCmd(m.scanEvents)

	case scanTotalMsg:
		m.scanTotal = msg.total
		return m, waitForScanEventCmd(m.scanEvents)

	case scanProgressMsg:
		m.scanDone++
		m.rows = append(m.rows, Row{Result: msg.result})
		return m, waitForScanEventCmd(m.scanEvents)

	case scanDoneMsg:
		m.scanEvents = nil
		m.rows = make([]Row, len(msg.results))
		for i, res := range msg.results {
			m.rows[i] = Row{Result: res}
		}
		m.cursor = 0
		m.selected = make(map[int]bool)
		m.pullStates = make(map[int]pullState)
		m.confirmTargets = nil
		m.state = stateReady
		return m, nil

	case scanErrorMsg:
		m.scanEvents = nil
		m.scanErr = msg.err
		m.rows = nil
		m.state = stateReady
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
		return m, nil

	case stateReady:
		switch key {
		case "q":
			return m, tea.Quit
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
			m.banner = ""
		case "down", "j":
			if m.cursor < len(m.rows)-1 {
				m.cursor++
			}
			m.banner = ""
		case "space", " ":
			if m.cursor >= 0 && m.cursor < len(m.rows) {
				if IsUpdatable(m.rows[m.cursor].Result.Kind) {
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
		case "a":
			count := 0
			for i, row := range m.rows {
				if IsUpdatable(row.Result.Kind) {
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
		case "n":
			m.selected = make(map[int]bool)
			m.banner = ""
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

func (m Model) restartScan() (Model, tea.Cmd) {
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
	return m, tea.Batch(m.spinner.Tick, m.startScanCmd())
}

func (m Model) resolveTargets() []int {
	if len(m.selected) > 0 {
		var targets []int
		for i := range m.rows {
			if m.selected[i] && IsUpdatable(m.rows[i].Result.Kind) {
				targets = append(targets, i)
			}
		}
		return targets
	}
	if m.cursor >= 0 && m.cursor < len(m.rows) && IsUpdatable(m.rows[m.cursor].Result.Kind) {
		return []int{m.cursor}
	}
	return nil
}

func (m Model) updatableCount() int {
	count := 0
	for _, row := range m.rows {
		if IsUpdatable(row.Result.Kind) {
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

func (m Model) startScanCmd() tea.Cmd {
	rt := m.runtime
	checker := m.checker
	ctx := m.ctx
	concurrency := m.concurrency

	return func() tea.Msg {
		ch := make(chan tea.Msg, 16)
		go func() {
			defer close(ch)
			if rt == nil {
				ch <- scanErrorMsg{err: fmt.Errorf("no container runtime configured")}
				return
			}
			if checker == nil {
				ch <- scanErrorMsg{err: fmt.Errorf("no registry checker configured")}
				return
			}

			images, err := rt.ListImages(ctx)
			if err != nil {
				ch <- scanErrorMsg{err: err}
				return
			}

			ch <- scanTotalMsg{total: len(images)}
			if len(images) == 0 {
				ch <- scanDoneMsg{}
				return
			}

			inputs := ImagesToInputs(images)
			results := checker.CheckAll(ctx, inputs, concurrency, func(res registry.CheckResult) {
				ch <- scanProgressMsg{result: res}
			})
			ch <- scanDoneMsg{results: results}
		}()
		return scanStreamMsg{events: ch}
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
		b.WriteString(m.renderInteractiveTable(false))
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
	b.WriteString(styleBannerWarn.Render(fmt.Sprintf("Pull %d image(s)? [y/N]", len(m.confirmTargets))))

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
	rows := make([][]string, len(m.rows))
	for i, row := range m.rows {
		res := row.Result
		updatable := IsUpdatable(res.Kind)

		prefix := "  "
		if showCursor && i == m.cursor {
			prefix = "> "
		}
		checkCol := prefix + FormatCheckbox(updatable, m.selected[i])

		statusCol := FormatStatus(res.Kind, m.icons)
		if ps, ok := m.pullStates[i]; ok {
			statusCol = m.formatPullStatus(ps)
		}

		rows[i] = []string{
			checkCol,
			ImageName(res.Reference),
			FormatCurrent(res),
			FormatLatest(res),
			statusCol,
		}
	}

	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(styleTableBorder).
		Headers("", "IMAGE", "CURRENT", "LATEST", "STATUS").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				return styleTableHeader
			}
			if showCursor && row == m.cursor {
				return styleTableCell.Inherit(styleCursorRow)
			}
			return styleTableCell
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
	res := m.rows[m.cursor].Result

	var lines []string
	lines = append(lines, styleHeader.Render("What will change"))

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

// RenderTable renders a non-interactive rounded-border table of check results.
func RenderTable(results []registry.CheckResult, icons bool) string {
	rows := make([][]string, len(results))
	for i, res := range results {
		rows[i] = []string{
			ImageName(res.Reference),
			FormatCurrent(res),
			FormatLatest(res),
			FormatStatus(res.Kind, icons),
		}
	}

	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(styleTableBorder).
		Headers("IMAGE", "CURRENT", "LATEST", "STATUS").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				return styleTableHeader
			}
			return styleTableCell
		})

	return t.Render()
}
