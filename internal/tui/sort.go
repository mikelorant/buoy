package tui

import (
	"slices"
	"strings"

	"github.com/mikelorant/buoy/internal/registry"
	"github.com/mikelorant/buoy/internal/runtime"
)

type naturalRun struct {
	text    string
	isDigit bool
}

func splitNaturalRuns(s string) []naturalRun {
	if s == "" {
		return nil
	}
	var runs []naturalRun
	start := 0
	inDigit := isASCIIDigit(s[0])
	for i := 1; i < len(s); i++ {
		d := isASCIIDigit(s[i])
		if d != inDigit {
			runs = append(runs, naturalRun{text: s[start:i], isDigit: inDigit})
			start = i
			inDigit = d
		}
	}
	runs = append(runs, naturalRun{text: s[start:], isDigit: inDigit})
	return runs
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func compareDigitRuns(a, b string) int {
	na := strings.TrimLeft(a, "0")
	nb := strings.TrimLeft(b, "0")
	if len(na) < len(nb) {
		return -1
	}
	if len(na) > len(nb) {
		return 1
	}
	return strings.Compare(na, nb)
}

// NaturalCompare compares a and b in natural order by splitting each string
// into digit and non-digit runs. Digit runs are compared numerically without
// integer overflow; non-digit runs are compared case-insensitively with an exact
// string tie-breaker.
func NaturalCompare(a, b string) int {
	if a == b {
		return 0
	}
	runsA := splitNaturalRuns(a)
	runsB := splitNaturalRuns(b)

	n := min(len(runsA), len(runsB))
	for i := range n {
		ra, rb := runsA[i], runsB[i]
		if ra.isDigit && rb.isDigit {
			if cmp := compareDigitRuns(ra.text, rb.text); cmp != 0 {
				return cmp
			}
			continue
		}
		if cmp := strings.Compare(strings.ToLower(ra.text), strings.ToLower(rb.text)); cmp != 0 {
			return cmp
		}
	}

	if len(runsA) < len(runsB) {
		return -1
	}
	if len(runsA) > len(runsB) {
		return 1
	}
	return strings.Compare(a, b)
}

func sortImageName(ref string) string {
	return strings.TrimPrefix(ImageName(ref), "localhost/")
}

// SortImages sorts images in-place in natural order by image name, tag, and
// full reference.
func SortImages(images []runtime.LocalImage) {
	slices.SortStableFunc(images, func(a, b runtime.LocalImage) int {
		if cmp := NaturalCompare(sortImageName(a.Reference), sortImageName(b.Reference)); cmp != 0 {
			return cmp
		}
		if cmp := NaturalCompare(a.Tag, b.Tag); cmp != 0 {
			return cmp
		}
		return NaturalCompare(a.Reference, b.Reference)
	})
}

// SortResults sorts check results in-place in natural order by image name,
// current tag, and full reference.
func SortResults(results []registry.CheckResult) {
	slices.SortStableFunc(results, func(a, b registry.CheckResult) int {
		if cmp := NaturalCompare(sortImageName(a.Reference), sortImageName(b.Reference)); cmp != 0 {
			return cmp
		}
		if cmp := NaturalCompare(a.CurrentTag, b.CurrentTag); cmp != 0 {
			return cmp
		}
		return NaturalCompare(a.Reference, b.Reference)
	})
}

// SortEntries sorts check entries in-place in natural order by image name,
// current tag, and full reference.
func SortEntries(entries []CheckEntry) {
	slices.SortStableFunc(entries, func(a, b CheckEntry) int {
		refA := entryReference(a)
		refB := entryReference(b)
		if cmp := NaturalCompare(sortImageName(refA), sortImageName(refB)); cmp != 0 {
			return cmp
		}
		tagA := a.Result.CurrentTag
		if tagA == "" {
			tagA = a.Image.Tag
		}
		tagB := b.Result.CurrentTag
		if tagB == "" {
			tagB = b.Image.Tag
		}
		if cmp := NaturalCompare(tagA, tagB); cmp != 0 {
			return cmp
		}
		return NaturalCompare(refA, refB)
	})
}

func entryReference(e CheckEntry) string {
	if e.Result.Reference != "" {
		return e.Result.Reference
	}
	return e.Image.Reference
}
