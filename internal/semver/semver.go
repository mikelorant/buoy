// Package semver parses container image tags and finds the best upgrade
// among candidate tags.
package semver

import (
	"regexp"
	"strings"

	mssemver "github.com/Masterminds/semver/v3"
)

// UpdateKind classifies the result of an update check.
type UpdateKind int

const (
	UpdateNone UpdateKind = iota
	UpdatePatch
	UpdateMinor
	UpdateMajor
	UpdateDigest
	UpdateError
	UpdateSkipped
)

// String returns a lowercase name for the update kind.
func (k UpdateKind) String() string {
	switch k {
	case UpdateNone:
		return "none"
	case UpdatePatch:
		return "patch"
	case UpdateMinor:
		return "minor"
	case UpdateMajor:
		return "major"
	case UpdateDigest:
		return "digest"
	case UpdateError:
		return "error"
	case UpdateSkipped:
		return "skipped"
	default:
		return "unknown"
	}
}

// ParsedTag is a container image tag split into its numeric version core and
// the remaining suffix (for example "-apache" in "25.0.13-apache").
type ParsedTag struct {
	Raw     string
	HasV    bool
	Version *mssemver.Version
	Suffix  string

	// Parts is the number of numeric components written in the tag (1 to 3).
	// "14" has one part and is padded to Version 14.0.0.
	Parts int
	// Prerelease reports whether the suffix starts with a prerelease marker
	// such as -rc1, -alpha, -beta or -dev.
	Prerelease bool

	prerelease string
}

var (
	tagPattern        = regexp.MustCompile(`^(v?)(\d+(?:\.\d+)?(?:\.\d+)?)([-+._].*)?$`)
	prereleasePattern = regexp.MustCompile(`^([-+._](rc|alpha|beta|dev|preview|pre)(?:[-.]?(\d+))?)(?:$|[-.+_])`)
)

// ParseTag splits a container tag into a numeric version and a suffix. It
// returns false when the tag is not semver-like (for example "latest").
func ParseTag(tag string) (ParsedTag, bool) {
	m := tagPattern.FindStringSubmatch(tag)
	if m == nil {
		return ParsedTag{}, false
	}

	core := m[2]
	parts := strings.Count(core, ".") + 1
	padded := core + strings.Repeat(".0", 3-parts)

	version, err := mssemver.NewVersion(padded)
	if err != nil {
		return ParsedTag{}, false
	}

	suffix := m[3]
	var prerelease string
	if pm := prereleasePattern.FindStringSubmatch(strings.ToLower(suffix)); pm != nil {
		prerelease = pm[2]
		if pm[3] != "" {
			prerelease += "." + pm[3]
		}
	}

	return ParsedTag{
		Raw:        tag,
		HasV:       m[1] == "v",
		Version:    version,
		Suffix:     suffix,
		Parts:      parts,
		Prerelease: prerelease != "",
		prerelease: prerelease,
	}, true
}

// variant returns the suffix with any leading prerelease marker removed, so
// "-rc1-alpine" and "-alpine" share the variant "-alpine".
func (p ParsedTag) variant() string {
	if !p.Prerelease {
		return p.Suffix
	}
	marker := prereleasePattern.FindStringSubmatch(strings.ToLower(p.Suffix))
	return p.Suffix[len(marker[1]):]
}

// FindBestUpgrade returns the highest candidate tag newer than currentTag.
//
// Candidates must share the current tag's "v" prefix, number of version
// components and variant suffix (such as "-apache" or "-alpine"). Prerelease
// candidates are ignored unless currentTag is itself a prerelease. When no
// candidate is newer, or currentTag is not semver, it returns "" and
// UpdateNone.
func FindBestUpgrade(currentTag string, candidateTags []string) (bestTag string, kind UpdateKind) {
	current, ok := ParseTag(currentTag)
	if !ok {
		return "", UpdateNone
	}

	var best ParsedTag
	for _, candidateTag := range candidateTags {
		candidate, ok := ParseTag(candidateTag)
		if !ok {
			continue
		}
		if candidate.HasV != current.HasV || candidate.Parts != current.Parts {
			continue
		}
		if candidate.Prerelease && !current.Prerelease {
			continue
		}
		if candidate.variant() != current.variant() {
			continue
		}
		if !isNewer(candidate, current) {
			continue
		}
		if best.Version == nil || isNewer(candidate, best) {
			best = candidate
		}
	}

	if best.Version == nil {
		return "", UpdateNone
	}

	switch {
	case best.Version.Major() != current.Version.Major():
		kind = UpdateMajor
	case best.Version.Minor() != current.Version.Minor():
		kind = UpdateMinor
	default:
		kind = UpdatePatch
	}

	return best.Raw, kind
}

// isNewer reports whether a is strictly newer than b.
func isNewer(a, b ParsedTag) bool {
	if cmp := a.Version.Compare(b.Version); cmp != 0 {
		return cmp > 0
	}
	if a.Prerelease != b.Prerelease {
		return !a.Prerelease
	}
	if !a.Prerelease {
		return false
	}
	return comparePrerelease(a.prerelease, b.prerelease) > 0
}

func comparePrerelease(a, b string) int {
	aLabel, aNum, aHasNum := strings.Cut(a, ".")
	bLabel, bNum, bHasNum := strings.Cut(b, ".")
	if aLabel != bLabel {
		return strings.Compare(aLabel, bLabel)
	}
	if aHasNum != bHasNum {
		if aHasNum {
			return 1
		}
		return -1
	}
	if !aHasNum {
		return 0
	}
	return compareNumericStrings(aNum, bNum)
}

func compareNumericStrings(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) > len(b) {
			return 1
		}
		return -1
	}
	return strings.Compare(a, b)
}
