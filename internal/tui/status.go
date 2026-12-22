package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/semver"
)

const (
	glyphUpToDate = "\uf058 "     // Nerd Font check-circle
	glyphUnknown  = "\uf059 "     // Nerd Font question-circle
	glyphUpdate   = "\uf0aa "     // Nerd Font arrow-circle-up
	glyphDigest   = "\U000f1377 " // Nerd Font nf-md-refresh_circle

	glyphRegLocal  = "\U000f07c0 " // Nerd Font nf-md-desktop_classic
	glyphRegGitHub = "\U000f02a4 " // Nerd Font nf-md-github
	glyphRegAWS    = "\uf270 "     // Nerd Font nf-fa-amazon
	glyphRegDocker = "\U000f0868 " // Nerd Font nf-md-docker
	glyphRegRemote = "\U000f015f " // Nerd Font nf-md-cloud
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
	case semver.UpdateDigest:
		return glyphDigest
	case semver.UpdatePatch, semver.UpdateMinor, semver.UpdateMajor:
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
	case semver.UpdateDigest:
		return styleStatusCyan
	case semver.UpdatePatch:
		return styleStatusBlue
	case semver.UpdateMinor:
		return styleStatusYellow
	case semver.UpdateMajor:
		return styleStatusMagenta
	case semver.UpdateNone:
		return styleStatusGreen
	case semver.UpdateSkipped, semver.UpdateError:
		return styleStatusGray
	default:
		return styleStatusGray
	}
}

// FormatStatus renders the glyph (when icons is true) and colored status label.
// Returns "" for skipped rows so the STATUS column stays uncluttered.
func FormatStatus(kind semver.UpdateKind, icons bool) string {
	if kind == semver.UpdateSkipped {
		return ""
	}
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

// FormatImageDisplay formats the image repository name for table display,
// adding a color-coded Nerd Font registry glyph and shortening well-known
// registry hosts when icons is true.
func FormatImageDisplay(ref string, repoDigests []string, icons bool) string {
	name := ImageName(ref)
	if !icons || name == "" {
		return name
	}
	if len(repoDigests) == 0 || strings.HasPrefix(name, "localhost/") {
		return styleRegLocal.Render(glyphRegLocal) + strings.TrimPrefix(name, "localhost/")
	}

	host, rest, hasSlash := strings.Cut(name, "/")
	if !hasSlash {
		return styleRegDocker.Render(glyphRegDocker) + name
	}

	switch {
	case host == "ghcr.io":
		return styleRegGitHub.Render(glyphRegGitHub) + rest
	case isAWSECRHost(host):
		return styleRegAWS.Render(glyphRegAWS) + rest
	case host == "docker.io" || host == "index.docker.io":
		return styleRegDocker.Render(glyphRegDocker) + strings.TrimPrefix(rest, "library/")
	case !hasRegistryHost(host):
		return styleRegDocker.Render(glyphRegDocker) + name
	default:
		return styleRegRemote.Render(glyphRegRemote) + name
	}
}

func isAWSECRHost(host string) bool {
	if host == "public.ecr.aws" {
		return true
	}
	account, after, ok := strings.Cut(host, ".dkr.ecr.")
	if !ok || account == "" {
		return false
	}
	region, ok := strings.CutSuffix(after, ".amazonaws.com")
	return ok && region != "" && !strings.Contains(region, ".")
}

func hasRegistryHost(firstSegment string) bool {
	return strings.ContainsAny(firstSegment, ".:") || firstSegment == "localhost"
}

// TruncateText truncates s so its rendered display width is at most maxWidth,
// appending "…" when truncated. Preserves ANSI escape sequences cleanly and
// is safe for maxWidth <= 1.
func TruncateText(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxWidth {
		return s
	}
	if maxWidth == 1 {
		return "…"
	}
	return ansi.Truncate(s, maxWidth, "…")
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

// FormatTag formats the TAG column for a CheckResult.
func FormatTag(res registry.CheckResult) string {
	if res.CurrentTag != "" {
		return res.CurrentTag
	}
	if _, dig, found := strings.Cut(res.Reference, "@"); found {
		return "@" + ShortDigest(dig)
	}
	if res.CurrentDigest != "" {
		return "@" + ShortDigest(res.CurrentDigest)
	}
	return "-"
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
// Returns "" (empty cell) when no update is available.
func FormatLatest(res registry.CheckResult) string {
	switch res.Kind {
	case semver.UpdatePatch, semver.UpdateMinor, semver.UpdateMajor:
		return res.LatestTag
	case semver.UpdateDigest:
		if res.RemoteDigest != "" {
			return "@" + ShortDigest(res.RemoteDigest)
		}
		return ""
	default:
		return ""
	}
}

// FormatCheckbox formats the selection column for a row.
func FormatCheckbox(updatable, selected bool) string {
	if !updatable {
		return " "
	}
	if selected {
		return styleCheckboxSelected.Render("●")
	}
	return "○"
}

// FormatSize formats the SIZE column value, returning "-" when empty.
func FormatSize(size string) string {
	trimmed := strings.TrimSpace(size)
	if trimmed == "" {
		return "-"
	}
	return trimmed
}

// FormatAge parses created and formats it as a human-readable relative age
// compared to now, or "-" when created is empty or unparseable.
func FormatAge(created string, now time.Time) string {
	t, ok := parseCreatedTime(created)
	if !ok {
		return "-"
	}

	d := now.Sub(t)
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return pluralUnit(int(d/time.Minute), "minute")
	}
	if d < 24*time.Hour {
		return pluralUnit(int(d/time.Hour), "hour")
	}

	days := int(d / (24 * time.Hour))
	if days < 14 {
		return pluralUnit(days, "day")
	}
	if days < 60 {
		return pluralUnit(days/7, "week")
	}
	if days < 365 {
		months := days / 30
		if months > 11 {
			months = 11
		}
		return pluralUnit(months, "month")
	}
	return pluralUnit(days/365, "year")
}

func pluralUnit(n int, unit string) string {
	if n == 1 {
		return "1 " + unit + " ago"
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}

func parseCreatedTime(created string) (time.Time, bool) {
	s := strings.TrimSpace(created)
	if s == "" {
		return time.Time{}, false
	}

	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 +0000 UTC",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}

	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(secs, 0).UTC(), true
	}

	return time.Time{}, false
}
