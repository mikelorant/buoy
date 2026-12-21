package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/semver"
)

const (
	glyphUpToDate = "\uf058 " // Nerd Font check-circle
	glyphUnknown  = "\uf059 " // Nerd Font question-circle
	glyphUpdate   = "\uf0aa " // Nerd Font arrow-circle-up
)

// IsUpdatable reports whether kind represents an available update that can be pulled.
func IsUpdatable(kind semver.UpdateKind) bool {
	switch kind {
	case semver.UpdateDigest, semver.UpdatePatch, semver.UpdateMinor, semver.UpdateMajor:
		return true
	default:
		return false
	}
}

// StatusGlyph returns the Nerd Font glyph prefix for kind when icons is true.
func StatusGlyph(kind semver.UpdateKind, icons bool) string {
	if !icons {
		return ""
	}
	switch kind {
	case semver.UpdateNone:
		return glyphUpToDate
	case semver.UpdateSkipped, semver.UpdateError:
		return glyphUnknown
	case semver.UpdateDigest, semver.UpdatePatch, semver.UpdateMinor, semver.UpdateMajor:
		return glyphUpdate
	default:
		return glyphUnknown
	}
}

// StatusLabel returns the human-readable label for kind.
func StatusLabel(kind semver.UpdateKind) string {
	switch kind {
	case semver.UpdateDigest:
		return "New digest"
	case semver.UpdatePatch:
		return "Patch"
	case semver.UpdateMinor:
		return "Minor"
	case semver.UpdateMajor:
		return "Major"
	case semver.UpdateNone:
		return "Up to date"
	case semver.UpdateSkipped:
		return "Skipped"
	case semver.UpdateError:
		return "Error"
	default:
		return "Unknown"
	}
}

// StatusStyle returns the lipgloss style associated with kind.
func StatusStyle(kind semver.UpdateKind) lipgloss.Style {
	switch kind {
	case semver.UpdateDigest, semver.UpdatePatch:
		return styleStatusBlue
	case semver.UpdateMinor:
		return styleStatusYellow
	case semver.UpdateMajor:
		return styleStatusRed
	case semver.UpdateNone:
		return styleStatusGreen
	case semver.UpdateSkipped, semver.UpdateError:
		return styleStatusGray
	default:
		return styleStatusGray
	}
}

// FormatStatus renders the glyph (when icons is true) and colored status label.
func FormatStatus(kind semver.UpdateKind, icons bool) string {
	return StatusStyle(kind).Render(StatusGlyph(kind, icons) + StatusLabel(kind))
}

// ImageName extracts the repository portion of ref (without tag or digest).
func ImageName(ref string) string {
	if repo, _, found := strings.Cut(ref, "@"); found {
		return repo
	}
	lastSlash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > lastSlash {
		return ref[:colon]
	}
	return ref
}

// ShortDigest returns a 7-character short hex digest from a "sha256:..." string.
func ShortDigest(digest string) string {
	d := strings.TrimSpace(digest)
	if d == "" {
		return ""
	}
	if _, hexPart, found := strings.Cut(d, ":"); found {
		d = hexPart
	}
	if len(d) > 7 {
		return d[:7]
	}
	return d
}

// FormatCurrent formats the CURRENT column for a CheckResult.
func FormatCurrent(res registry.CheckResult) string {
	tag := res.CurrentTag
	if tag == "" {
		if _, dig, found := strings.Cut(res.Reference, "@"); found {
			return "@" + ShortDigest(dig)
		}
		if res.CurrentDigest != "" {
			return "@" + ShortDigest(res.CurrentDigest)
		}
		return "-"
	}
	if res.Kind == semver.UpdateDigest && res.CurrentDigest != "" {
		return fmt.Sprintf("%s (%s)", tag, ShortDigest(res.CurrentDigest))
	}
	if _, isSemver := semver.ParseTag(tag); !isSemver && res.CurrentDigest != "" {
		return fmt.Sprintf("%s (%s)", tag, ShortDigest(res.CurrentDigest))
	}
	return tag
}

// FormatLatest formats the LATEST column for a CheckResult.
func FormatLatest(res registry.CheckResult) string {
	switch res.Kind {
	case semver.UpdatePatch, semver.UpdateMinor, semver.UpdateMajor:
		if res.LatestTag != "" {
			return res.LatestTag
		}
		return "-"
	case semver.UpdateDigest:
		tag := res.LatestTag
		if tag == "" {
			tag = res.CurrentTag
		}
		if res.RemoteDigest != "" {
			return fmt.Sprintf("%s (%s)", tag, ShortDigest(res.RemoteDigest))
		}
		if tag != "" {
			return tag
		}
		return "-"
	default:
		return "-"
	}
}

// FormatCheckbox formats the selection column for a row.
func FormatCheckbox(updatable, selected bool) string {
	if !updatable {
		return "   "
	}
	if selected {
		return styleCheckboxSelected.Render("[x]")
	}
	return "[ ]"
}
