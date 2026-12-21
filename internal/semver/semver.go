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
}

var (
	tagPattern        = regexp.MustCompile(`^(v?)(\d+(?:\.\d+)?(?:\.\d+)?)([-+._].*)?$`)
	prereleasePattern = regexp.MustCompile(`^([-+._](?:rc|alpha|beta|dev|preview|pre)(?:[-.]?\d+)?)(?:$|[-.+_])`)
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

	return ParsedTag{
		Raw:        tag,
		HasV:       m[1] == "v",
		Version:    version,
		Suffix:     m[3],
		Parts:      parts,
		Prerelease: prereleasePattern.MatchString(strings.ToLower(m[3])),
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
		if !candidate.Version.GreaterThan(current.Version) {
			continue
		}
		if best.Version == nil || candidate.Version.GreaterThan(best.Version) {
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
