package git

import (
	"strings"

	"github.com/vatsalpatel/litmus/internal/core"
)

// LineMap maps new-file line numbers onto a pull request diff the way GitHub
// does, so findings can be posted as inline review comments.
//
// GitHub only accepts a review comment on a line that appears in the PR diff:
// with the modern API, a RIGHT-side line (an added or context line of some
// hunk, numbered in the new file); a multi-line comment must also start and
// end in the same hunk. The legacy API addresses the same lines by "position":
// the 1-based offset below the file's first @@ header, counting every later
// hunk header and "\ No newline" marker as a line.
//
// The diff must be computed the way GitHub computes the PR diff: from the
// merge base of base and head, with 3 lines of context (see DiffMergeBase).
type LineMap struct {
	files map[string]*fileLines
}

type fileLines struct {
	hunks []hunkSpan
	right map[int]rightLine // new-file line -> info
}

// hunkSpan is the contiguous RIGHT-side line range covered by one hunk.
type hunkSpan struct{ start, end int }

type rightLine struct {
	hunk     int
	position int
	added    bool
}

// NewLineMap indexes the RIGHT side of every file in diffs.
func NewLineMap(diffs []core.FileDiff) *LineMap {
	m := &LineMap{files: make(map[string]*fileLines, len(diffs))}
	for _, d := range diffs {
		if d.IsDeleted {
			continue
		}
		fl := &fileLines{right: map[int]rightLine{}}
		pos := 0
		for hi, h := range d.Hunks {
			if hi > 0 {
				pos++ // the @@ header of every hunk after the first counts as a line
			}
			n := h.NewStart
			span := hunkSpan{start: h.NewStart, end: h.NewStart - 1}
			for _, l := range h.Lines {
				pos++
				switch {
				case strings.HasPrefix(l, "+"):
					fl.right[n] = rightLine{hunk: hi, position: pos, added: true}
					span.end = n
					n++
				case strings.HasPrefix(l, "-"), strings.HasPrefix(l, `\`):
				default: // context
					fl.right[n] = rightLine{hunk: hi, position: pos}
					span.end = n
					n++
				}
			}
			fl.hunks = append(fl.hunks, span)
		}
		m.files[d.Path] = fl
	}
	return m
}

// Commentable reports whether a comment may be placed on line of path (RIGHT side).
func (m *LineMap) Commentable(path string, line int) bool {
	_, ok := m.lookup(path, line)
	return ok
}

// Added reports whether line of path was added by the diff.
func (m *LineMap) Added(path string, line int) bool {
	rl, ok := m.lookup(path, line)
	return ok && rl.added
}

// Position returns GitHub's legacy diff position for a RIGHT-side line.
func (m *LineMap) Position(path string, line int) (int, bool) {
	rl, ok := m.lookup(path, line)
	return rl.position, ok
}

func (m *LineMap) lookup(path string, line int) (rightLine, bool) {
	fl := m.files[path]
	if fl == nil {
		return rightLine{}, false
	}
	rl, ok := fl.right[line]
	return rl, ok
}

// Anchor is a commentable placement for a finding.
type Anchor struct {
	Path      string
	StartLine int // == Line for a single-line comment
	Line      int
	// Exact is true when the anchor covers the requested range exactly, so a
	// replacement suggestion for that range can be applied as-is.
	Exact bool
}

// Anchor fits [start, end] of path into a single hunk: the hunk holding the
// first added line in the range (else the first commentable line), clipped to
// the range. ok is false when no line of the range is in the diff.
func (m *LineMap) Anchor(path string, start, end int) (Anchor, bool) {
	fl := m.files[path]
	if fl == nil || start < 1 {
		return Anchor{}, false
	}
	if end < start {
		end = start
	}
	hunk := -1
	for l := start; l <= end; l++ {
		rl, ok := fl.right[l]
		if !ok {
			continue
		}
		if hunk < 0 {
			hunk = rl.hunk
		}
		if rl.added {
			hunk = rl.hunk
			break
		}
	}
	if hunk < 0 {
		return Anchor{}, false
	}
	span := fl.hunks[hunk]
	a := Anchor{Path: path, StartLine: max(start, span.start), Line: min(end, span.end)}
	a.Exact = a.StartLine == start && a.Line == end
	return a, true
}
