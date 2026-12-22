package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	colorBlue    = lipgloss.Color("4") // ANSI 34
	colorYellow  = lipgloss.Color("3") // ANSI 33
	colorRed     = lipgloss.Color("1") // ANSI 31
	colorGreen   = lipgloss.Color("2") // ANSI 32
	colorGray    = lipgloss.Color("8") // ANSI 90
	colorCyan    = lipgloss.Color("6") // ANSI 36
	colorMagenta = lipgloss.Color("5") // ANSI 35
	colorWhite   = lipgloss.Color("7") // ANSI 37

	colorCursorBg = lipgloss.Color("236")

	styleStatusBlue    = lipgloss.NewStyle().Foreground(colorBlue)
	styleStatusYellow  = lipgloss.NewStyle().Foreground(colorYellow)
	styleStatusMagenta = lipgloss.NewStyle().Foreground(colorMagenta)
	styleStatusGreen   = lipgloss.NewStyle().Foreground(colorGreen)
	styleStatusGray    = lipgloss.NewStyle().Foreground(colorGray)
	styleStatusCyan    = lipgloss.NewStyle().Foreground(colorCyan)

	styleRegDocker = lipgloss.NewStyle().Foreground(lipgloss.Color("#2496ED"))
	styleRegAWS    = lipgloss.NewStyle().Foreground(lipgloss.Color("#FF9900"))
	styleRegGitHub = lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF"))
	styleRegRemote = lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF"))
	styleRegLocal  = lipgloss.NewStyle().Foreground(colorGray)

	styleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorCyan)

	styleSubtitle = lipgloss.NewStyle().
			Foreground(colorWhite)

	styleHeader = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorWhite)

	styleCursorRow = lipgloss.NewStyle().
			Bold(true).
			Background(colorCursorBg)

	styleCheckboxSelected = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorCyan)

	styleBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colorGray).
			Padding(0, 1)

	styleConfirmBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colorYellow).
			Padding(1, 2)

	styleBannerInfo = lipgloss.NewStyle().
			Foreground(colorCyan)

	styleBannerWarn = lipgloss.NewStyle().
			Foreground(colorYellow)

	styleBannerError = lipgloss.NewStyle().
				Foreground(colorRed)

	styleBannerSuccess = lipgloss.NewStyle().
				Foreground(colorGreen)

	styleHelp = lipgloss.NewStyle().
			Foreground(colorWhite)

	styleTableHeader = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorWhite).
				Padding(0, 1)

	styleTableCell = lipgloss.NewStyle().
			Padding(0, 1)

	styleTableBorder = lipgloss.NewStyle().
				Foreground(colorGray)
)

// applyCursorRowBg re-applies the cursor row's bold and background SGR
// attributes after any inner SGR reset inside a pre-styled table cell so the
// highlight spans the entire cell width without gaps.
func applyCursorRowBg(cell string, bg color.Color) string {
	if bg == nil || !strings.Contains(cell, "\x1b[") {
		return cell
	}
	reapply := ansi.Style{}.Bold().BackgroundColor(bg).String()
	return strings.NewReplacer(
		"\x1b[0m", "\x1b[0m"+reapply,
		"\x1b[m", "\x1b[m"+reapply,
		"\x1b[49m", "\x1b[49m"+reapply,
	).Replace(cell)
}
