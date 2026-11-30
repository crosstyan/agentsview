package vcc

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ParseLineRanges parses specs such as "10-30", "18-20,23-40", "L18-20,L23-40", or "42".
func ParseLineRanges(spec string) ([]LineRange, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, fmt.Errorf("line range spec is required (e.g. 10-30 or 18-20,23-40)")
	}
	parts := strings.Split(trimmed, ",")
	ranges := make([]LineRange, 0, len(parts))
	for _, raw := range parts {
		token := strings.TrimSpace(raw)
		if token == "" {
			continue
		}
		token = strings.TrimPrefix(token, "L")
		token = strings.TrimPrefix(token, "l")
		if a, b, ok := strings.Cut(token, "-"); ok {
			a = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(a), "L"), "l")
			b = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(b), "L"), "l")
			start, err := strconv.Atoi(a)
			if err != nil || start < 1 {
				return nil, fmt.Errorf("invalid range start in %q", raw)
			}
			end, err := strconv.Atoi(b)
			if err != nil || end < start {
				return nil, fmt.Errorf("invalid range end in %q", raw)
			}
			ranges = append(ranges, LineRange{Start: start, End: end})
		} else {
			n, err := strconv.Atoi(token)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("invalid line number %q", raw)
			}
			ranges = append(ranges, LineRange{Start: n, End: n})
		}
	}
	if len(ranges) == 0 {
		return nil, fmt.Errorf("no valid line ranges in %q", spec)
	}
	return ranges, nil
}

// ReadRanges dereferences 1-based canonical line ranges from chunk.FullLines.
func ReadRanges(chunk *Chunk, ranges []LineRange, contextLines int) (ReadResult, error) {
	if chunk == nil {
		return ReadResult{}, fmt.Errorf("nil chunk")
	}
	if len(ranges) == 0 {
		return ReadResult{}, fmt.Errorf("no line ranges provided")
	}
	if contextLines < 0 {
		contextLines = 0
	}
	total := len(chunk.FullLines)
	if total == 0 {
		return ReadResult{
			Chunk:       chunk.Index,
			TotalChunks: chunk.TotalChunks,
			TotalLines:  0,
		}, nil
	}

	expanded := make([]LineRange, 0, len(ranges))
	for _, r := range ranges {
		if r.Start > total {
			return ReadResult{}, fmt.Errorf("line %d exceeds chunk length (%d lines)", r.Start, total)
		}
		start := max(r.Start-contextLines, 1)
		end := min(r.End+contextLines, total)
		expanded = append(expanded, LineRange{Start: start, End: end})
	}
	sort.Slice(expanded, func(i, j int) bool {
		if expanded[i].Start != expanded[j].Start {
			return expanded[i].Start < expanded[j].Start
		}
		return expanded[i].End < expanded[j].End
	})
	merged := make([]LineRange, 0, len(expanded))
	for _, r := range expanded {
		if len(merged) == 0 || r.Start > merged[len(merged)-1].End+1 {
			merged = append(merged, r)
		} else if r.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = r.End
		}
	}

	var b strings.Builder
	for i, r := range merged {
		if i > 0 {
			b.WriteString("---\n")
		}
		for lineNo := r.Start; lineNo <= r.End; lineNo++ {
			fmt.Fprintf(&b, "%d: %s\n", lineNo, RedactDisplayBlobs(chunk.FullLines[lineNo-1]))
		}
	}
	return ReadResult{
		Chunk:       chunk.Index,
		TotalChunks: chunk.TotalChunks,
		TotalLines:  total,
		Ranges:      merged,
		Content:     strings.TrimSuffix(b.String(), "\n"),
	}, nil
}

// SliceLines returns a line-aligned page of text starting at 1-based startLine
// bounded by maxBytes. Always emits at least one line when available so callers
// make forward progress.
func SliceLines(text string, startLine, maxBytes int) (content string, truncated bool, nextStartLine int) {
	if text == "" {
		return "", false, 0
	}
	lines := strings.Split(text, "\n")
	if startLine <= 1 {
		startLine = 1
	}
	if startLine > len(lines) {
		return "", false, 0
	}
	if maxBytes <= 0 {
		return strings.Join(lines[startLine-1:], "\n"), false, 0
	}

	var b strings.Builder
	idx := startLine - 1
	for idx < len(lines) {
		line := lines[idx]
		extra := len(line)
		if b.Len() > 0 {
			extra++ // newline
		}
		if b.Len() > 0 && b.Len()+extra > maxBytes {
			return b.String(), true, idx + 1
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		idx++
	}
	return b.String(), false, 0
}
