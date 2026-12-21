package tui

import (
	"charm.land/lipgloss/v2"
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

	styleStatusBlue   = lipgloss.NewStyle().Foreground(colorBlue)
	styleStatusYellow = lipgloss.NewStyle().Foreground(colorYellow)
	styleStatusRed    = lipgloss.NewStyle().Foreground(colorRed)
	styleStatusGreen  = lipgloss.NewStyle().Foreground(colorGreen)
	styleStatusGray   = lipgloss.NewStyle().Foreground(colorGray)

	styleRegDocker = lipgloss.NewStyle().Foreground(lipgloss.Color("#2496ED"))
	styleRegAWS    = lipgloss.NewStyle().Foreground(lipgloss.Color("#FF9900"))
	styleRegGitHub = lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF"))
	styleRegLocal  = lipgloss.NewStyle().Foreground(colorGray)

	styleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorCyan)

	styleSubtitle = lipgloss.NewStyle().
			Foreground(colorGray)

	styleHeader = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorWhite)

	styleCursorRow = lipgloss.NewStyle().
			Bold(true).
			Background(lipgloss.Color("236"))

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
			Foreground(colorGray)

	styleTableHeader = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorWhite).
				Padding(0, 1)

	styleTableCell = lipgloss.NewStyle().
			Padding(0, 1)

	styleTableBorder = lipgloss.NewStyle().
				Foreground(colorGray)
)
