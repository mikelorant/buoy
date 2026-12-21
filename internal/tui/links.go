package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
)

const (
	maxLinkTracks = 2
	linkLeaderGap = 3 // 1 space + at least 2 "─" chars before Track 0
)

var linkColors = []color.Color{
	colorCyan,
	colorMagenta,
	colorBlue,
	colorYellow,
	colorGreen,
}

// LinkRow is the minimal per-row input needed to lay out shared-hash rails.
type LinkRow struct {
	ImageName string
	ImageID   string
}

// LinkRenderResult holds the formatted IMAGE cells (with right-side rails or
// overflow badges) and duplicate flags (true for sibling rows after the first
// occurrence of each shared ImageID).
type LinkRenderResult struct {
	ImageCells  []string
	IsDuplicate []bool
}

type linkGroup struct {
	id       string
	rows     []int
	firstRow int
	lastRow  int
	track    int // 0..maxLinkTracks-1, or -1 for overflow
	style    lipgloss.Style
}

// RenderLinks computes right-side 2-track shared-hash connecting rails and
// duplicate size markers for an ordered slice of rows.
func RenderLinks(rows []LinkRow) LinkRenderResult {
	n := len(rows)
	res := LinkRenderResult{
		ImageCells:  make([]string, n),
		IsDuplicate: make([]bool, n),
	}
	if n == 0 {
		return res
	}

	byID := make(map[string][]int)
	var idOrder []string
	for i, r := range rows {
		id := normalizeImageID(r.ImageID)
		if id == "" {
			continue
		}
		if len(byID[id]) == 0 {
			idOrder = append(idOrder, id)
		}
		byID[id] = append(byID[id], i)
	}

	var groups []*linkGroup
	rowGroup := make([]*linkGroup, n)
	for _, id := range idOrder {
		indices := byID[id]
		if len(indices) < 2 {
			continue
		}
		for _, idx := range indices[1:] {
			res.IsDuplicate[idx] = true
		}
		c := linkColors[len(groups)%len(linkColors)]
		g := &linkGroup{
			id:       id,
			rows:     indices,
			firstRow: indices[0],
			lastRow:  indices[len(indices)-1],
			track:    -1,
			style:    lipgloss.NewStyle().Foreground(c),
		}
		groups = append(groups, g)
		for _, idx := range indices {
			rowGroup[idx] = g
		}
	}

	if len(groups) == 0 {
		for i, r := range rows {
			res.ImageCells[i] = r.ImageName
		}
		return res
	}

	// Greedy lowest-free-track assignment.
	var trackEnd [maxLinkTracks]int
	for t := range trackEnd {
		trackEnd[t] = -1
	}
	var trackGroups [maxLinkTracks][]*linkGroup
	numTracks := 0
	for _, g := range groups {
		for t := range maxLinkTracks {
			if trackEnd[t] < g.firstRow {
				g.track = t
				trackEnd[t] = g.lastRow
				trackGroups[t] = append(trackGroups[t], g)
				if t+1 > numTracks {
					numTracks = t + 1
				}
				break
			}
		}
	}

	leftText := make([]string, n)
	leftWidth := make([]int, n)
	maxLeftWidth := 0
	for i, r := range rows {
		g := rowGroup[i]
		if g != nil && g.track < 0 {
			badgeText := "≡ " + shortLinkID(g.id)
			leftText[i] = r.ImageName + " " + g.style.Render(badgeText)
			leftWidth[i] = lipgloss.Width(r.ImageName) + 1 + lipgloss.Width(badgeText)
		} else {
			leftText[i] = r.ImageName
			leftWidth[i] = lipgloss.Width(r.ImageName)
		}
		if leftWidth[i] > maxLeftWidth {
			maxLeftWidth = leftWidth[i]
		}
	}

	if numTracks == 0 {
		for i := range rows {
			res.ImageCells[i] = leftText[i]
		}
		return res
	}

	track0Col := maxLeftWidth + linkLeaderGap

	activeGroupAt := func(t, rowIdx int) *linkGroup {
		for _, g := range trackGroups[t] {
			if g.firstRow < rowIdx && rowIdx < g.lastRow {
				return g
			}
		}
		return nil
	}

	connectorFor := func(g *linkGroup, rowIdx int) string {
		switch rowIdx {
		case g.firstRow:
			return "╮"
		case g.lastRow:
			return "╯"
		default:
			return "┤"
		}
	}

	for i := range rows {
		var b strings.Builder
		b.WriteString(leftText[i])

		g := rowGroup[i]
		if g != nil && g.track >= 0 {
			b.WriteByte(' ')
			leaderLen := track0Col - (leftWidth[i] + 1)
			if leaderLen > 0 {
				b.WriteString(g.style.Render(strings.Repeat("─", leaderLen)))
			}
			conn := connectorFor(g, i)
			if g.track == 0 {
				b.WriteString(g.style.Render(conn))
				if numTracks == 2 {
					b.WriteByte(' ')
					if g1 := activeGroupAt(1, i); g1 != nil {
						b.WriteString(g1.style.Render("│"))
					} else {
						b.WriteByte(' ')
					}
				}
			} else {
				// g.track == 1: cross track 0, then draw ─ and connector on track 1.
				if g0 := activeGroupAt(0, i); g0 != nil {
					b.WriteString(g0.style.Render("┼"))
				} else {
					b.WriteString(g.style.Render("─"))
				}
				b.WriteString(g.style.Render("─" + conn))
			}
		} else {
			spaces := track0Col - leftWidth[i]
			if spaces > 0 {
				b.WriteString(strings.Repeat(" ", spaces))
			}
			for t := range numTracks {
				if t > 0 {
					b.WriteByte(' ')
				}
				if gt := activeGroupAt(t, i); gt != nil {
					b.WriteString(gt.style.Render("│"))
				} else {
					b.WriteByte(' ')
				}
			}
		}

		res.ImageCells[i] = b.String()
	}

	return res
}

func shortLinkID(id string) string {
	id = normalizeImageID(id)
	if len(id) > 4 {
		return id[:4]
	}
	return id
}
