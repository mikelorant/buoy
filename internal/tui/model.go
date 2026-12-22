package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
	"github.com/mikelorant/buoy/internal/semver"
)

const defaultConcurrency = 6

const helpReadyText = "[↑/↓ j/k] move  [space] toggle  [a] all  [n] none  [enter/u] pull  [d] delete  [g] group  [r] re-scan  [q] quit"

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
	stateConfirmDelete
	stateDeleting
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

	pullStreamMsg struct {
		pos    int
		rowIdx int
		events <-chan tea.Msg
	}
	pullProgressMsg struct {
		pos      int
		rowIdx   int
		progress runtime.PullProgress
	}
	pullResultMsg struct {
		pos    int
		rowIdx int
		err    error
	}

	deleteResultMsg struct {
		rowIdx int
		ref    string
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

	state        viewState
	spinner      spinner.Model
	titleSpinner spinner.Model

	scanGen    int
	scanEvents <-chan tea.Msg
	scanDone   int
	scanTotal  int
	scanErr    error

	rows        []Row
	cursor      int
	selected    map[int]bool
	groupByHash bool

	confirmTargets []int
	deleteTarget   int
	pullStates     map[int]pullState
	pullPos        int
	pullBar        progress.Model
	pullEvents     <-chan tea.Msg
	pullProgress   *runtime.PullProgress
	pullPercent    float64

	banner      string
	bannerIsErr bool

	width  int
	height int
}

var (
	pingPongSliceSpinner = spinner.Spinner{
		Frames: []string{
			"\U000f0a9e", "\U000f0a9f", "\U000f0aa0", "\U000f0aa1",
			"\U000f0aa2", "\U000f0aa3", "\U000f0aa4", "\U000f0aa5",
			"\U000f0aa4", "\U000f0aa3", "\U000f0aa2", "\U000f0aa1",
			"\U000f0aa0", "\U000f0a9f",
		},
		FPS: 120 * time.Millisecond,
	}
	rotatingClockSpinner = spinner.Spinner{
		Frames: []string{
			"\U000f143f", "\U000f1440", "\U000f1441", "\U000f1442",
			"\U000f1443", "\U000f1444", "\U000f1445", "\U000f1446",
			"\U000f1447", "\U000f1448", "\U000f1449", "\U000f144a",
		},
		FPS: 120 * time.Millisecond,
	}
)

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
	rowSpinnerPreset := spinner.Dot
	titleSpinnerPreset := spinner.Dot
	if opts.Icons {
		rowSpinnerPreset = pingPongSliceSpinner
		titleSpinnerPreset = rotatingClockSpinner
	}
	sp := spinner.New(
		spinner.WithSpinner(rowSpinnerPreset),
		spinner.WithStyle(lipgloss.NewStyle().Foreground(colorGray)),
	)
	tsp := spinner.New(
		spinner.WithSpinner(titleSpinnerPreset),
		spinner.WithStyle(lipgloss.NewStyle().Foreground(colorWhite)),
	)
	pb := progress.New(
		progress.WithColors(colorCyan, colorBlue),
		progress.WithWidth(40),
	)
	return Model{
		ctx:          ctx,
		runtime:      opts.Runtime,
		checker:      opts.Checker,
		icons:        opts.Icons,
		concurrency:  concurrency,
		nowFn:        nowFn,
		state:        stateScanning,
		spinner:      sp,
		titleSpinner: tsp,
		pullBar:      pb,
		selected:     make(map[int]bool),
		deleteTarget: -1,
		pullStates:   make(map[int]pullState),
	}
}

func (m Model) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// Init starts the spinners and launches the initial image listing.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.spinner.Tick, m.titleSpinner.Tick, m.listImagesCmd())
}

// Update handles Bubble Tea messages and transitions state.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if msg.Width > 0 {
			m.pullBar.SetWidth(max(20, min(60, msg.Width-24)))
		}
		return m, nil

	case spinner.TickMsg:
		if m.state == stateScanning || m.state == stateUpdating || m.state == stateDeleting {
			var cmd1, cmd2 tea.Cmd
			m.spinner, cmd1 = m.spinner.Update(msg)
			m.titleSpinner, cmd2 = m.titleSpinner.Update(msg)
			return m, tea.Batch(cmd1, cmd2)
		}
		return m, nil

	case progress.FrameMsg:
		if m.state == stateUpdating {
			var cmd tea.Cmd
			m.pullBar, cmd = m.pullBar.Update(msg)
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
		m.cursor = 0
		m.selected = make(map[int]bool)
		m.pullStates = make(map[int]pullState)
		m.confirmTargets = nil
		m.rows = make([]Row, len(images))
		for i, img := range images {
			if len(img.RepoDigests) == 0 || strings.HasPrefix(img.Reference, "localhost/") {
				m.rows[i] = Row{
					Image: img,
					Result: registry.CheckResult{
						Reference:  img.Reference,
						CurrentTag: img.Tag,
						LatestTag:  img.Tag,
						Kind:       semver.UpdateSkipped,
					},
					Checking: false,
				}
			} else {
				m.rows[i] = Row{
					Image: img,
					Result: registry.CheckResult{
						Reference:  img.Reference,
						CurrentTag: img.Tag,
					},
					Checking: true,
				}
			}
		}
		if m.groupByHash {
			m.applySortOrder()
		}

		var toCheck []runtime.LocalImage
		for _, row := range m.rows {
			if row.Checking {
				toCheck = append(toCheck, row.Image)
			}
		}
		m.scanTotal = len(toCheck)

		if len(images) == 0 || len(toCheck) == 0 {
			m.scanEvents = nil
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
		return m, m.startCheckCmd(m.rows)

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

	case pullStreamMsg:
		if msg.pos != m.pullPos {
			return m, nil
		}
		m.pullEvents = msg.events
		return m, waitForPullEventCmd(m.pullEvents)

	case pullProgressMsg:
		if msg.pos != m.pullPos {
			return m, nil
		}
		p := msg.progress
		m.pullProgress = &p
		m.pullPercent = pullProgressPercent(p)
		cmd := m.pullBar.SetPercent(m.pullPercent)
		return m, tea.Batch(cmd, waitForPullEventCmd(m.pullEvents))

	case pullResultMsg:
		m.pullEvents = nil
		m.pullProgress = nil
		m.pullPercent = 0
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
			resetCmd := m.pullBar.SetPercent(0)
			return m, tea.Batch(resetCmd, m.pullNextCmd(nextPos))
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

	case deleteResultMsg:
		m.deleteTarget = -1
		m.state = stateReady
		if msg.err != nil {
			m.banner = fmt.Sprintf("Failed to delete %s: %v", msg.ref, msg.err)
			m.bannerIsErr = true
			return m, nil
		}
		if msg.rowIdx >= 0 && msg.rowIdx < len(m.rows) {
			m.rows = append(m.rows[:msg.rowIdx], m.rows[msg.rowIdx+1:]...)
			nextSelected := make(map[int]bool, len(m.selected))
			for idx, on := range m.selected {
				if !on || idx == msg.rowIdx {
					continue
				}
				if idx > msg.rowIdx {
					nextSelected[idx-1] = true
				} else {
					nextSelected[idx] = true
				}
			}
			m.selected = nextSelected

			nextPullStates := make(map[int]pullState, len(m.pullStates))
			for idx, ps := range m.pullStates {
				if idx == msg.rowIdx {
					continue
				}
				if idx > msg.rowIdx {
					nextPullStates[idx-1] = ps
				} else {
					nextPullStates[idx] = ps
				}
			}
			m.pullStates = nextPullStates

			if m.cursor >= len(m.rows) {
				m.cursor = max(0, len(m.rows)-1)
			}
		}
		m.banner = fmt.Sprintf("Deleted %s.", msg.ref)
		m.bannerIsErr = false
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

	case stateReady, stateDone:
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
		case "g":
			m.toggleGroupByHash()
			return m, nil
		case "d":
			if len(m.rows) == 0 || m.cursor < 0 || m.cursor >= len(m.rows) {
				return m, nil
			}
			m.deleteTarget = m.cursor
			m.banner = ""
			m.bannerIsErr = false
			m.state = stateConfirmDelete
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
			nextPullStates := make(map[int]pullState, len(m.pullStates)+len(m.confirmTargets))
			for idx, ps := range m.pullStates {
				if ps.status == pullUpdated {
					nextPullStates[idx] = ps
				}
			}
			for i, idx := range m.confirmTargets {
				if i == 0 {
					nextPullStates[idx] = pullState{status: pullPulling}
				} else {
					nextPullStates[idx] = pullState{status: pullPending}
				}
			}
			m.pullStates = nextPullStates
			m.pullPos = 0
			m.pullEvents = nil
			m.pullProgress = nil
			m.pullPercent = 0
			m.state = stateUpdating
			return m, tea.Batch(m.spinner.Tick, m.titleSpinner.Tick, m.pullBar.SetPercent(0), m.pullNextCmd(0))
		case "n", "N", "esc":
			m.confirmTargets = nil
			m.state = stateReady
		case "q":
			return m, tea.Quit
		}
		return m, nil

	case stateUpdating, stateDeleting:
		// Ignore quit/navigation while pulling or deleting unless ctrl+c (handled above).
		return m, nil

	case stateConfirmDelete:
		switch key {
		case "y", "Y", "enter":
			if m.deleteTarget < 0 || m.deleteTarget >= len(m.rows) {
				m.deleteTarget = -1
				m.state = stateReady
				return m, nil
			}
			m.state = stateDeleting
			return m, tea.Batch(m.spinner.Tick, m.deleteImageCmd(m.deleteTarget))
		case "n", "N", "esc":
			m.deleteTarget = -1
			m.state = stateReady
		case "q":
			return m, tea.Quit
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
			} else if m.pullStates[m.cursor].status == pullUpdated {
				m.banner = "Selected image has already been updated."
				m.bannerIsErr = false
			} else if m.isRowUpdatable(m.cursor) {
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
		for i := range m.rows {
			if m.isRowUpdatable(i) {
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
	m.deleteTarget = -1
	m.pullStates = make(map[int]pullState)
	m.pullPos = 0
	m.pullEvents = nil
	m.pullProgress = nil
	m.pullPercent = 0
	m.banner = ""
	m.bannerIsErr = false
	return m, tea.Batch(m.spinner.Tick, m.titleSpinner.Tick, m.listImagesCmd())
}

func (m Model) hasCheckingRows() bool {
	for _, row := range m.rows {
		if row.Checking {
			return true
		}
	}
	return false
}

func (m Model) isRowUpdatable(idx int) bool {
	return idx >= 0 && idx < len(m.rows) && !m.rows[idx].Checking && IsUpdatable(m.rows[idx].Result.Kind) && m.pullStates[idx].status != pullUpdated
}

func (m Model) resolveTargets() []int {
	if len(m.selected) > 0 {
		var targets []int
		for i := range m.rows {
			if m.selected[i] && m.isRowUpdatable(i) {
				targets = append(targets, i)
			}
		}
		return targets
	}
	if m.isRowUpdatable(m.cursor) {
		return []int{m.cursor}
	}
	return nil
}

func (m Model) updatableCount() int {
	count := 0
	for i := range m.rows {
		if m.isRowUpdatable(i) {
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

func (m Model) startCheckCmd(rows []Row) tea.Cmd {
	checker := m.checker
	ctx := m.ctx
	concurrency := m.concurrency
	gen := m.scanGen

	var toCheck []runtime.LocalImage
	indicesByRef := make(map[string][]int)
	for i, row := range rows {
		if !row.Checking {
			continue
		}
		toCheck = append(toCheck, row.Image)
		indicesByRef[row.Image.Reference] = append(indicesByRef[row.Image.Reference], i)
	}

	return func() tea.Msg {
		ch := make(chan tea.Msg, max(16, len(toCheck)+1))
		go func() {
			defer close(ch)
			var mu sync.Mutex

			inputs := ImagesToInputs(toCheck)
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

func (m Model) deleteImageCmd(rowIdx int) tea.Cmd {
	rt := m.runtime
	ctx := m.ctx
	ref := m.rows[rowIdx].Image.Reference

	return func() tea.Msg {
		if rt == nil {
			return deleteResultMsg{rowIdx: rowIdx, ref: ref, err: fmt.Errorf("no container runtime configured")}
		}
		err := rt.DeleteImage(ctx, ref)
		return deleteResultMsg{rowIdx: rowIdx, ref: ref, err: err}
	}
}

func (m Model) pullNextCmd(pos int) tea.Cmd {
	idx := m.confirmTargets[pos]
	newRef := m.rows[idx].Result.NewReference
	rt := m.runtime
	ctx := m.ctx

	return func() tea.Msg {
		ch := make(chan tea.Msg, 32)
		go func() {
			defer close(ch)
			err := rt.PullImageWithProgress(ctx, newRef, func(p runtime.PullProgress) {
				ch <- pullProgressMsg{pos: pos, rowIdx: idx, progress: p}
			})
			ch <- pullResultMsg{pos: pos, rowIdx: idx, err: err}
		}()
		return pullStreamMsg{pos: pos, rowIdx: idx, events: ch}
	}
}

func waitForPullEventCmd(ch <-chan tea.Msg) tea.Cmd {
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

func pullProgressPercent(p runtime.PullProgress) float64 {
	var pct float64
	switch {
	case p.TotalBytes > 0:
		pct = float64(p.TotalDownloaded) / float64(p.TotalBytes)
	case p.LayersTotal > 0:
		pct = float64(p.LayersDone) / float64(p.LayersTotal)
	default:
		return 0
	}
	if pct < 0 {
		return 0
	}
	if pct > 1 {
		return 1
	}
	return pct
}

// View renders the interactive TUI.
func (m Model) View() tea.View {
	var b strings.Builder

	if m.state == stateScanning {
		header, body := m.renderScanning()
		b.WriteString(header)
		b.WriteString("\n\n")
		b.WriteString(body)
	} else {
		b.WriteString(m.renderHeader())
		b.WriteString("\n\n")

		switch m.state {
		case stateReady:
			b.WriteString(m.renderReady())
		case stateConfirm:
			b.WriteString(m.renderConfirm())
		case stateConfirmDelete:
			b.WriteString(m.renderConfirmDelete())
		case stateDeleting:
			b.WriteString(m.renderDeleting())
		case stateUpdating, stateDone:
			b.WriteString(m.renderUpdatingOrDone())
		}
	}

	return tea.NewView(b.String())
}

func (m Model) renderHeader() string {
	rtKind := "unknown"
	if m.runtime != nil {
		rtKind = string(m.runtime.Kind())
	}
	s := ComputeDiskSummary(m.rows)
	updates := m.updatableCount()

	var summaryText string
	switch {
	case s.TotalImages == 0:
		summaryText = fmt.Sprintf(" · %s · 0 images · %d updates", rtKind, updates)
	case s.UniqueImages < s.TotalImages:
		summaryText = fmt.Sprintf(" · %s · %d images · %d unique · %d updates · %s on disk · %s shared",
			rtKind, s.TotalImages, s.UniqueImages, updates,
			runtime.FormatBytes(s.TotalBytes), runtime.FormatBytes(s.SharedBytes))
	default:
		summaryText = fmt.Sprintf(" · %s · %d images · %d updates · %s on disk",
			rtKind, s.TotalImages, updates, runtime.FormatBytes(s.TotalBytes))
	}

	return styleTitle.Render("buoy") + styleSubtitle.Render(summaryText)
}

func (m Model) renderScanning() (header, body string) {
	if len(m.rows) == 0 {
		var b strings.Builder
		progress := fmt.Sprintf("Checking local images... (%d/%d)", m.scanDone, m.scanTotal)
		b.WriteString(fmt.Sprintf("%s %s\n\n", m.spinner.View(), progress))
		b.WriteString(styleHelp.Render("[q] quit"))
		return m.renderHeader(), b.String()
	}

	tableStr := m.renderInteractiveTable(true)
	leftHeader := m.renderHeader()
	rightProgress := m.titleSpinner.View() + " " + styleSubtitle.Render(fmt.Sprintf("%d/%d", m.scanDone, m.scanTotal))

	firstLine, _, _ := strings.Cut(tableStr, "\n")
	tableWidth := lipgloss.Width(firstLine)
	gap := tableWidth - lipgloss.Width(leftHeader) - lipgloss.Width(rightProgress)
	if gap < 1 {
		gap = 1
	}
	header = leftHeader + strings.Repeat(" ", gap) + rightProgress

	var b strings.Builder
	b.WriteString(tableStr)
	if m.banner != "" {
		b.WriteString("\n\n")
		b.WriteString(styleBannerWarn.Render(m.banner))
	}
	b.WriteString("\n\n")
	b.WriteString(styleHelp.Render("[↑/↓ j/k] move  [space] toggle  [a] all  [n] none  [q] quit"))
	return header, b.String()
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
		if m.banner != "" {
			b.WriteString("\n\n")
			if m.bannerIsErr {
				b.WriteString(styleBannerError.Render(m.banner))
			} else if strings.HasPrefix(m.banner, "Deleted ") {
				b.WriteString(styleBannerSuccess.Render(m.banner))
			} else {
				b.WriteString(styleBannerWarn.Render(m.banner))
			}
		}
		b.WriteString("\n\n")
		b.WriteString(styleHelp.Render("[r] re-scan  [q] quit"))
		return b.String()
	}

	b.WriteString(m.renderInteractiveTable(true))

	if m.banner != "" {
		b.WriteString("\n\n")
		if m.bannerIsErr {
			b.WriteString(styleBannerError.Render(m.banner))
		} else if strings.HasPrefix(m.banner, "Deleted ") {
			b.WriteString(styleBannerSuccess.Render(m.banner))
		} else {
			b.WriteString(styleBannerWarn.Render(m.banner))
		}
	}

	b.WriteString("\n\n")
	b.WriteString(styleHelp.Render(helpReadyText))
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

func (m Model) renderConfirmDelete() string {
	var b strings.Builder
	b.WriteString(styleHeader.Render("Confirm image deletion"))
	b.WriteString("\n\n")

	if m.deleteTarget >= 0 && m.deleteTarget < len(m.rows) {
		img := m.rows[m.deleteTarget].Image
		if img.Size != "" {
			b.WriteString(fmt.Sprintf("  • %s (%s)\n", img.Reference, img.Size))
		} else {
			b.WriteString(fmt.Sprintf("  • %s\n", img.Reference))
		}
		b.WriteString("\n")
		b.WriteString(styleBannerWarn.Render(fmt.Sprintf("Delete %s? [y/enter]", img.Reference)))
	}

	var out strings.Builder
	out.WriteString(styleConfirmBox.Render(b.String()))
	out.WriteString("\n\n")
	out.WriteString(styleHelp.Render("[y/enter] confirm delete  [n/esc] cancel  [q] quit"))
	return out.String()
}

func (m Model) renderDeleting() string {
	var b strings.Builder
	b.WriteString(m.renderInteractiveTable(true))

	ref := "image"
	if m.deleteTarget >= 0 && m.deleteTarget < len(m.rows) && m.rows[m.deleteTarget].Image.Reference != "" {
		ref = m.rows[m.deleteTarget].Image.Reference
	}
	b.WriteString("\n\n")
	b.WriteString(styleBannerInfo.Render(fmt.Sprintf("%s Deleting %s...", m.spinner.View(), ref)))
	b.WriteString("\n\n")
	b.WriteString(styleHelp.Render("[ctrl+c] abort"))
	return b.String()
}

func (m Model) renderUpdatingOrDone() string {
	var b strings.Builder
	b.WriteString(m.renderInteractiveTable(true))

	if m.state == stateUpdating {
		b.WriteString("\n\n")
		b.WriteString(m.renderPullProgress())
		b.WriteString("\n\n")
		b.WriteString(styleHelp.Render("[ctrl+c] abort"))
		return b.String()
	}

	if m.banner != "" {
		b.WriteString("\n\n")
		if m.bannerIsErr {
			b.WriteString(styleBannerError.Render(m.banner))
		} else if strings.HasPrefix(m.banner, "Updated ") || strings.HasPrefix(m.banner, "Deleted ") {
			b.WriteString(styleBannerSuccess.Render(m.banner))
		} else {
			b.WriteString(styleBannerWarn.Render(m.banner))
		}
	}

	b.WriteString("\n\n")
	b.WriteString(styleHelp.Render(helpReadyText))
	return b.String()
}

func (m Model) renderPullProgress() string {
	var currentRef string
	if m.pullPos >= 0 && m.pullPos < len(m.confirmTargets) {
		idx := m.confirmTargets[m.pullPos]
		currentRef = m.rows[idx].Result.NewReference
		if currentRef == "" {
			currentRef = m.rows[idx].Image.Reference
		}
	}
	if currentRef == "" {
		currentRef = "image"
	}

	var lines []string
	lines = append(lines, styleBannerInfo.Render(fmt.Sprintf("%s Pulling %s (%d/%d)...",
		m.spinner.View(), currentRef, m.pullPos+1, len(m.confirmTargets))))

	p := m.pullProgress
	var overallMeta string
	switch {
	case p != nil && p.TotalBytes > 0:
		overallMeta = fmt.Sprintf("%s / %s",
			runtime.FormatBytes(p.TotalDownloaded), runtime.FormatBytes(p.TotalBytes))
	case p != nil && p.LayersTotal > 0:
		overallMeta = fmt.Sprintf("%d/%d layers", p.LayersDone, p.LayersTotal)
	default:
		overallMeta = "preparing..."
	}
	lines = append(lines, fmt.Sprintf("%s  %s", m.pullBar.ViewAs(m.pullPercent), styleSubtitle.Render(overallMeta)))

	if p != nil {
		var layerLine string
		switch {
		case p.LayerID != "" && p.LayerTotalBytes > 0:
			layerLine = fmt.Sprintf("Layer %s: %s / %s · %d/%d layers done",
				p.LayerID,
				runtime.FormatBytes(p.LayerCurrentBytes),
				runtime.FormatBytes(p.LayerTotalBytes),
				p.LayersDone,
				p.LayersTotal,
			)
		case p.LayerID != "" && p.Status != "":
			layerLine = fmt.Sprintf("Layer %s: %s · %d/%d layers done",
				p.LayerID, p.Status, p.LayersDone, p.LayersTotal)
		case p.LayerID != "":
			layerLine = fmt.Sprintf("Layer %s · %d/%d layers done",
				p.LayerID, p.LayersDone, p.LayersTotal)
		case p.Status != "" && p.LayersTotal > 0:
			layerLine = fmt.Sprintf("%s · %d/%d layers done",
				p.Status, p.LayersDone, p.LayersTotal)
		case p.Status != "":
			layerLine = p.Status
		}
		if layerLine != "" {
			lines = append(lines, styleSubtitle.Render(layerLine))
		}
	}

	return styleBox.Render(strings.Join(lines, "\n"))
}

const (
	defaultImageMaxWidth = 28
	minImageMaxWidth     = 18
	maxImageMaxWidth     = 48
	linkRailReserve      = 6
)

func computeImageMaxWidth(termWidth, otherColsWidth, numCols int, hasSharedIDs bool, neededImgWidth int) int {
	if termWidth <= 0 {
		if neededImgWidth > 0 && neededImgWidth < defaultImageMaxWidth {
			return neededImgWidth
		}
		return defaultImageMaxWidth
	}
	overhead := (numCols + 1) + numCols*2 + otherColsWidth
	if hasSharedIDs {
		overhead += linkRailReserve
	}
	avail := max(termWidth-overhead, minImageMaxWidth)
	if neededImgWidth <= defaultImageMaxWidth {
		return min(defaultImageMaxWidth, avail)
	}
	return min(neededImgWidth, min(avail, maxImageMaxWidth))
}

func (m Model) renderInteractiveTable(showCursor bool) string {
	now := m.now()

	type rowCols struct {
		check  string
		size   string
		age    string
		tag    string
		latest string
		status string
	}

	cols := make([]rowCols, len(m.rows))
	idCounts := make(map[string]int, len(m.rows))
	hasSharedIDs := false

	maxSize := lipgloss.Width("SIZE")
	maxAge := lipgloss.Width("AGE")
	maxTag := lipgloss.Width("TAG")
	maxLatest := lipgloss.Width("LATEST")
	maxStatus := lipgloss.Width("STATUS")

	for i, row := range m.rows {
		res := row.Result
		updatable := m.isRowUpdatable(i)

		checkCol := FormatCheckbox(updatable, m.selected[i])
		sizeCol := FormatSize(row.Image.Size)
		if id := normalizeImageID(row.Image.ID); id != "" {
			idCounts[id]++
			if idCounts[id] >= 2 {
				hasSharedIDs = true
			}
		}

		ageCol := FormatAge(row.Image.Created, now)
		tagCol := FormatTag(res)
		latestCol := FormatLatest(res)
		statusCol := FormatStatus(res.Kind, m.icons)
		if row.Checking {
			latestCol = ""
			statusCol = m.spinner.View() + styleStatusGray.Render(" Checking")
		} else if ps, ok := m.pullStates[i]; ok {
			statusCol = m.formatPullStatus(ps)
		}

		cols[i] = rowCols{
			check:  checkCol,
			size:   sizeCol,
			age:    ageCol,
			tag:    tagCol,
			latest: latestCol,
			status: statusCol,
		}

		maxSize = max(maxSize, lipgloss.Width(sizeCol))
		maxAge = max(maxAge, lipgloss.Width(ageCol))
		maxTag = max(maxTag, lipgloss.Width(tagCol))
		maxLatest = max(maxLatest, lipgloss.Width(latestCol))
		maxStatus = max(maxStatus, lipgloss.Width(statusCol))
	}

	otherWidth := 1 + maxSize + maxAge + maxTag + maxLatest + maxStatus
	displays := make([]string, len(m.rows))
	neededImgWidth := 0
	for i, row := range m.rows {
		ref := row.Image.Reference
		if ref == "" {
			ref = row.Result.Reference
		}
		display := FormatImageDisplay(ref, row.Image.RepoDigests, m.icons)
		displays[i] = display
		if w := lipgloss.Width(display); w > neededImgWidth {
			neededImgWidth = w
		}
	}
	maxImgWidth := computeImageMaxWidth(m.width, otherWidth, 7, hasSharedIDs, neededImgWidth)

	linkRows := make([]LinkRow, len(m.rows))
	for i, row := range m.rows {
		linkRows[i] = LinkRow{
			ImageName: TruncateText(displays[i], maxImgWidth),
			ImageID:   row.Image.ID,
		}
	}
	links := RenderLinks(linkRows)

	rows := make([][]string, len(m.rows))
	for i := range m.rows {
		row := []string{
			cols[i].check,
			links.ImageCells[i],
			cols[i].tag,
			cols[i].latest,
			cols[i].size,
			cols[i].age,
			cols[i].status,
		}
		if showCursor && i == m.cursor {
			for c := range row {
				row[c] = applyCursorRowBg(row[c], colorCursorBg)
			}
		}
		rows[i] = row
	}

	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(styleTableBorder).
		Wrap(false).
		Headers("", "IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				style := styleTableHeader
				if col == 0 {
					style = style.Width(3).MaxWidth(3)
				} else if col == 4 {
					style = style.Align(lipgloss.Right)
				}
				return style
			}
			style := styleTableCell
			if showCursor && row == m.cursor {
				style = style.Inherit(styleCursorRow)
			}
			if col == 0 {
				style = style.Width(3).MaxWidth(3)
			} else if col == 4 {
				style = style.Align(lipgloss.Right)
			}
			return style
		})

	rendered := t.Render()
	if m.width > 0 {
		firstLine, _, _ := strings.Cut(rendered, "\n")
		if lipgloss.Width(firstLine) > m.width {
			t.Width(m.width)
			rendered = t.Render()
		}
	}

	return rendered
}

func (m Model) formatPullStatus(ps pullState) string {
	switch ps.status {
	case pullPending:
		return styleStatusGray.Render("Pending")
	case pullPulling:
		return m.spinner.View() + styleBannerInfo.Render(" Pulling...")
	case pullUpdated:
		return styleBannerSuccess.Render("Updated")
	case pullFailed:
		return styleBannerError.Render(fmt.Sprintf("Failed: %v", ps.err))
	default:
		return ""
	}
}

// DiskSummary summarizes total and deduplicated disk usage across local images.
type DiskSummary struct {
	TotalImages   int
	UniqueImages  int
	TotalBytes    int64
	SharedBytes   int64
	SharedIDCount int
}

// ComputeDiskSummary computes deduplicated disk usage from TUI rows.
func ComputeDiskSummary(rows []Row) DiskSummary {
	images := make([]runtime.LocalImage, len(rows))
	for i, r := range rows {
		images[i] = r.Image
	}
	return computeDiskSummaryImages(images)
}

func computeDiskSummaryImages(images []runtime.LocalImage) DiskSummary {
	var summary DiskSummary
	summary.TotalImages = len(images)
	if len(images) == 0 {
		return summary
	}

	idCounts := make(map[string]int)
	idSizes := make(map[string]int64)
	var idOrder []string

	for _, img := range images {
		sz, _ := runtime.ParseImageSize(img.Size)
		id := normalizeImageID(img.ID)
		if id == "" {
			summary.UniqueImages++
			summary.TotalBytes += sz
			continue
		}
		if idCounts[id] == 0 {
			idOrder = append(idOrder, id)
		}
		idCounts[id]++
		if sz > idSizes[id] {
			idSizes[id] = sz
		}
	}

	for _, id := range idOrder {
		summary.UniqueImages++
		sz := idSizes[id]
		summary.TotalBytes += sz
		if idCounts[id] >= 2 {
			summary.SharedIDCount++
			summary.SharedBytes += sz
		}
	}

	return summary
}

func formatDiskSummary(s DiskSummary) string {
	if s.TotalImages == 0 {
		return ""
	}
	totalStr := runtime.FormatBytes(s.TotalBytes)
	if s.UniqueImages < s.TotalImages {
		return fmt.Sprintf("%d images (%d unique) · %s on disk (%s shared across %d image IDs)",
			s.TotalImages, s.UniqueImages, totalStr, runtime.FormatBytes(s.SharedBytes), s.SharedIDCount)
	}
	return fmt.Sprintf("%d images · %s on disk", s.TotalImages, totalStr)
}

// FormatBottomTotal formats the deduplicated disk summary line displayed below the table.
func FormatBottomTotal(images []runtime.LocalImage) string {
	return formatDiskSummary(computeDiskSummaryImages(images))
}

func normalizeImageID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "sha256:")
}

func (m *Model) toggleGroupByHash() {
	m.groupByHash = !m.groupByHash
	m.applySortOrder()
}

func (m *Model) applySortOrder() {
	if len(m.rows) == 0 {
		return
	}
	type indexedRow struct {
		origIdx int
		row     Row
	}
	items := make([]indexedRow, len(m.rows))
	for i, r := range m.rows {
		items[i] = indexedRow{origIdx: i, row: r}
	}

	rowRef := func(r Row) string {
		if r.Result.Reference != "" {
			return r.Result.Reference
		}
		return r.Image.Reference
	}
	rowTag := func(r Row) string {
		if r.Result.CurrentTag != "" {
			return r.Result.CurrentTag
		}
		return r.Image.Tag
	}

	// Always establish canonical natural order first.
	slices.SortStableFunc(items, func(a, b indexedRow) int {
		refA, refB := rowRef(a.row), rowRef(b.row)
		if cmp := NaturalCompare(sortImageName(refA), sortImageName(refB)); cmp != 0 {
			return cmp
		}
		if cmp := NaturalCompare(rowTag(a.row), rowTag(b.row)); cmp != 0 {
			return cmp
		}
		return NaturalCompare(refA, refB)
	})

	if m.groupByHash {
		groupRank := make(map[string]int, len(items))
		for natIdx, item := range items {
			if id := normalizeImageID(item.row.Image.ID); id != "" {
				if _, exists := groupRank[id]; !exists {
					groupRank[id] = natIdx
				}
			}
		}
		ranks := make([]int, len(items))
		for natIdx, item := range items {
			if id := normalizeImageID(item.row.Image.ID); id != "" {
				ranks[natIdx] = groupRank[id]
			} else {
				ranks[natIdx] = natIdx
			}
		}
		type rankedItem struct {
			item   indexedRow
			natIdx int
			rank   int
		}
		ranked := make([]rankedItem, len(items))
		for i, item := range items {
			ranked[i] = rankedItem{item: item, natIdx: i, rank: ranks[i]}
		}
		slices.SortStableFunc(ranked, func(a, b rankedItem) int {
			if a.rank != b.rank {
				if a.rank < b.rank {
					return -1
				}
				return 1
			}
			if a.natIdx < b.natIdx {
				return -1
			}
			if a.natIdx > b.natIdx {
				return 1
			}
			return 0
		})
		for i, r := range ranked {
			items[i] = r.item
		}
	}

	newCursor := m.cursor
	newSelected := make(map[int]bool, len(m.selected))
	newPullStates := make(map[int]pullState, len(m.pullStates))
	for newIdx, item := range items {
		m.rows[newIdx] = item.row
		if item.origIdx == m.cursor {
			newCursor = newIdx
		}
		if m.selected[item.origIdx] {
			newSelected[newIdx] = true
		}
		if ps, ok := m.pullStates[item.origIdx]; ok {
			newPullStates[newIdx] = ps
		}
	}
	m.cursor = newCursor
	m.selected = newSelected
	m.pullStates = newPullStates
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

	displays := make([]string, len(sorted))
	neededImgWidth := 0
	for i, entry := range sorted {
		ref := entry.Image.Reference
		if ref == "" {
			ref = entry.Result.Reference
		}
		display := FormatImageDisplay(ref, entry.Image.RepoDigests, icons)
		displays[i] = display
		if w := lipgloss.Width(display); w > neededImgWidth {
			neededImgWidth = w
		}
	}
	maxImgWidth := computeImageMaxWidth(0, 0, 6, false, neededImgWidth)
	images := make([]runtime.LocalImage, len(sorted))
	linkRows := make([]LinkRow, len(sorted))
	for i, entry := range sorted {
		images[i] = entry.Image
		linkRows[i] = LinkRow{
			ImageName: TruncateText(displays[i], maxImgWidth),
			ImageID:   entry.Image.ID,
		}
	}
	links := RenderLinks(linkRows)

	rows := make([][]string, len(sorted))
	for i, entry := range sorted {
		res := entry.Result
		sizeCol := FormatSize(entry.Image.Size)
		rows[i] = []string{
			links.ImageCells[i],
			FormatTag(res),
			FormatLatest(res),
			sizeCol,
			FormatAge(entry.Image.Created, now),
			FormatStatus(res.Kind, icons),
		}
	}

	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(styleTableBorder).
		Wrap(false).
		Headers("IMAGE", "TAG", "LATEST", "SIZE", "AGE", "STATUS").
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				if col == 3 {
					return styleTableHeader.Align(lipgloss.Right)
				}
				return styleTableHeader
			}
			if col == 3 {
				return styleTableCell.Align(lipgloss.Right)
			}
			return styleTableCell
		})

	rendered := t.Render()
	if total := FormatBottomTotal(images); total != "" {
		return rendered + "\n" + styleSubtitle.Render(total)
	}
	return rendered
}
