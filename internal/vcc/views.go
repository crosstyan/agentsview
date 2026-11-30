package vcc

import (
	"fmt"
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

const (
	defaultBriefMaxBlockLines   = 40
	defaultAdaptiveMaxLinesNode = 12
)

// RenderFull emits the canonical Full view for one chunk.
// When numbered is true, each line is prefixed with its 1-based canonical line number.
func RenderFull(chunk *Chunk, numbered bool) string {
	if chunk == nil || len(chunk.FullLines) == 0 {
		return ""
	}
	if !numbered {
		return strings.Join(chunk.FullLines, "\n")
	}
	var b strings.Builder
	for i, line := range chunk.FullLines {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d: %s", i+1, line)
	}
	return b.String()
}

// RenderBrief emits VCC's UI-oriented brief skeleton with canonical line-range
// pointers into the Full view.
func RenderBrief(doc *Document, chunk *Chunk, opts BriefOptions) string {
	if chunk == nil {
		return ""
	}
	maxBlockLines := opts.MaxBlockLines
	if maxBlockLines <= 0 {
		maxBlockLines = defaultBriefMaxBlockLines
	}

	// Index tool result nodes by ToolUseID so each tool_call bullet carries both
	// call and result ranges: `* Read "foo.go" (L18-20,23-40)`.
	type resultRef struct {
		start int
		end   int
		isErr bool
	}
	toolResults := make(map[string]resultRef)
	for _, node := range chunk.Nodes {
		if node.Type == BlockToolResult || node.Type == BlockToolError {
			if node.ToolUseID != "" {
				toolResults[node.ToolUseID] = resultRef{
					start: node.StartLine,
					end:   node.EndLine,
					isErr: node.ToolError,
				}
			}
		}
	}

	var b strings.Builder
	if doc != nil {
		fmt.Fprintf(&b, "# VCC Brief | session=%s agent=%s project=%s chunk=%d/%d lines=%d",
			doc.Session.ID, doc.Session.Agent, doc.Session.Project,
			chunk.Index, chunk.TotalChunks, len(chunk.FullLines))
		if doc.TranscriptRevision != "" {
			fmt.Fprintf(&b, " rev=%s", doc.TranscriptRevision)
		}
		if chunk.TotalChunks > 1 {
			b.WriteString(" (higher chunk = newer)")
		}
		b.WriteString("\n\n")
	}

	lastRole := ""
	wroteAny := false

	ensureRoleHeader := func(role string) {
		if role == "" || role == lastRole {
			return
		}
		if wroteAny {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "[%s]\n\n", role)
		lastRole = role
		wroteAny = true
	}

	for _, node := range chunk.Nodes {
		switch node.Type {
		case BlockCompaction:
			if wroteAny {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "[compaction] summary (%d lines, %s)\n",
				len(node.Lines), FormatLineRef(node.StartLine, node.EndLine))
			lastRole = ""
			wroteAny = true

		case BlockUser, BlockAssistant:
			ensureRoleHeader(string(node.Type))
			if len(node.Lines) > maxBlockLines {
				for _, line := range node.Lines[:maxBlockLines] {
					b.WriteString(RedactDisplayBlobs(line))
					b.WriteByte('\n')
				}
				fmt.Fprintf(&b, "... (%d more lines, full %s)\n",
					len(node.Lines)-maxBlockLines, FormatLineRef(node.StartLine, node.EndLine))
			} else {
				for _, line := range node.Lines {
					b.WriteString(RedactDisplayBlobs(line))
					b.WriteByte('\n')
				}
			}

		case BlockThinking:
			if opts.HideThinkingRefs {
				continue
			}
			ensureRoleHeader(node.Role)
			fmt.Fprintf(&b, "* thinking (%d lines, %s)\n",
				len(node.Lines), FormatLineRef(node.StartLine, node.EndLine))

		case BlockToolCall:
			ensureRoleHeader(node.Role)
			res := toolResults[node.ToolUseID]
			ref := FormatPairedLineRef(node.StartLine, node.EndLine, res.start, res.end)
			summary := node.ToolSummary
			if summary == "" {
				summary = "* " + node.ToolName
			}
			var tags []string
			if res.isErr {
				tags = append(tags, "error")
			}
			if node.SubagentSessionID != "" {
				tags = append(tags, "subagent: "+node.SubagentSessionID)
			}
			if len(tags) > 0 {
				fmt.Fprintf(&b, "%s [%s] (%s)\n", summary, strings.Join(tags, ", "), ref)
			} else {
				fmt.Fprintf(&b, "%s (%s)\n", summary, ref)
			}
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

// Predicate decides whether a searchable IR node is relevant for RenderAdaptive.
type Predicate interface {
	Match(node Node) (matched bool, matchedLines []int, score *float64)
}

type regexPredicate struct {
	re      *regexp.Regexp
	sources map[string]bool
}

// RegexPredicate creates a relevance predicate backed by an RE2 regex and optional
// source filter (subset of "messages", "thinking", "tool_input", "tool_result").
func RegexPredicate(re *regexp.Regexp, sources []string) Predicate {
	var srcMap map[string]bool
	if len(sources) > 0 {
		srcMap = make(map[string]bool, len(sources))
		for _, s := range sources {
			srcMap[strings.ToLower(strings.TrimSpace(s))] = true
		}
	}
	return &regexPredicate{re: re, sources: srcMap}
}

func (p *regexPredicate) Match(node Node) (bool, []int, *float64) {
	if !node.Searchable || p.re == nil {
		return false, nil, nil
	}
	if len(p.sources) > 0 && !blockMatchesSources(node.Type, p.sources) {
		return false, nil, nil
	}
	var lines []int
	for i, line := range node.Lines {
		if p.re.MatchString(line) {
			lines = append(lines, node.StartLine+i)
		}
	}
	return len(lines) > 0, lines, nil
}

func blockMatchesSources(t BlockType, sources map[string]bool) bool {
	switch t {
	case BlockUser, BlockAssistant, BlockCompaction:
		return sources["messages"] || sources["message"]
	case BlockThinking:
		return sources["thinking"]
	case BlockToolCall:
		return sources["tool_input"]
	case BlockToolResult, BlockToolError:
		return sources["tool_result"]
	default:
		return false
	}
}

type matchPredicate struct {
	matches []db.ContentMatch
}

// MatchPredicate adapts agentsview hybrid/semantic/FTS/substring ContentMatch hits
// into VCC's relevance predicate rho.
func MatchPredicate(matches []db.ContentMatch) Predicate {
	return &matchPredicate{matches: matches}
}

func (p *matchPredicate) Match(node Node) (bool, []int, *float64) {
	if !node.Searchable || len(p.matches) == 0 {
		return false, nil, nil
	}
	matched := false
	var bestScore *float64
	for _, m := range p.matches {
		if !ordinalMatches(node.Ordinal, m) {
			continue
		}
		if !locationMatchesBlock(m.Location, node, m.ToolName) {
			continue
		}
		matched = true
		if m.Score != nil && (bestScore == nil || *m.Score > *bestScore) {
			v := *m.Score
			bestScore = &v
		}
	}
	return matched, nil, bestScore
}

func ordinalMatches(ordinal int, m db.ContentMatch) bool {
	if m.OrdinalRange[0] > 0 || m.OrdinalRange[1] > 0 {
		if ordinal >= m.OrdinalRange[0] && ordinal <= m.OrdinalRange[1] {
			return true
		}
	}
	return ordinal == m.Ordinal
}

func locationMatchesBlock(location string, node Node, toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(location)) {
	case "", "message", "messages":
		return node.Type == BlockUser || node.Type == BlockAssistant || node.Type == BlockCompaction
	case "thinking":
		return node.Type == BlockThinking
	case "tool_input":
		if node.Type != BlockToolCall {
			return false
		}
		return toolName == "" || strings.EqualFold(node.ToolName, toolName)
	case "tool_result":
		if node.Type != BlockToolResult && node.Type != BlockToolError {
			return false
		}
		return toolName == "" || strings.EqualFold(node.ToolName, toolName)
	default:
		return true
	}
}

// RenderAdaptive projects chunk through relevance predicate pred, preserving
// block roles and exact canonical line-range pointers into the Full view.
func RenderAdaptive(doc *Document, chunk *Chunk, pred Predicate, opts AdaptiveOptions) AdaptiveResult {
	res := AdaptiveResult{}
	if chunk == nil {
		return res
	}
	res.Chunk = chunk.Index
	res.TotalChunks = chunk.TotalChunks
	res.TotalLines = len(chunk.FullLines)

	modality := opts.Modality
	if modality == "" {
		modality = ModalityDocument
	}
	maxLines := opts.MaxLinesPerNode
	if maxLines <= 0 {
		maxLines = defaultAdaptiveMaxLinesNode
	}

	type evaluated struct {
		node         Node
		matched      bool
		matchedLines []int
		score        *float64
	}
	evals := make([]evaluated, 0, len(chunk.Nodes))
	for _, node := range chunk.Nodes {
		if !node.Searchable {
			continue
		}
		ok, mLines, score := pred.Match(node)
		evals = append(evals, evaluated{
			node:         node,
			matched:      ok,
			matchedLines: mLines,
			score:        score,
		})
		if ok {
			res.Matches = append(res.Matches, AdaptiveMatch{
				BlockType:    node.Type,
				Ordinal:      node.Ordinal,
				ToolName:     node.ToolName,
				StartLine:    node.StartLine,
				EndLine:      node.EndLine,
				Ref:          FormatLineRef(node.StartLine, node.EndLine),
				Score:        score,
				MatchedLines: mLines,
			})
		}
	}
	res.MatchedBlocks = len(res.Matches)
	if res.MatchedBlocks == 0 {
		return res
	}

	var b strings.Builder
	if doc != nil {
		fmt.Fprintf(&b, "# VCC Adaptive (%s) | session=%s agent=%s project=%s chunk=%d/%d matches=%d lines=%d",
			modality, doc.Session.ID, doc.Session.Agent, doc.Session.Project,
			chunk.Index, chunk.TotalChunks, res.MatchedBlocks, len(chunk.FullLines))
		if doc.TranscriptRevision != "" {
			fmt.Fprintf(&b, " rev=%s", doc.TranscriptRevision)
		}
		b.WriteString("\n\n")
	}

	if modality == ModalityIndex {
		for i, ev := range evals {
			if !ev.matched {
				continue
			}
			if i > 0 && b.Len() > 0 && !strings.HasSuffix(b.String(), "\n\n") {
				b.WriteByte('\n')
			}
			writeAdaptiveBlock(&b, ev.node, ev.matchedLines, ev.score, maxLines)
		}
		res.Content = strings.TrimRight(b.String(), "\n")
		return res
	}

	// Document modality: preserve chronological skeleton with elision ranges.
	elidedCount := 0
	elidedStart, elidedEnd := 0, 0
	flushElided := func() {
		if elidedCount == 0 {
			return
		}
		fmt.Fprintf(&b, "... %d block(s) elided (%s) ...\n\n",
			elidedCount, FormatLineRef(elidedStart, elidedEnd))
		elidedCount = 0
		elidedStart, elidedEnd = 0, 0
	}

	lastSection := -1
	for _, ev := range evals {
		if !ev.matched {
			if elidedCount == 0 {
				elidedStart = ev.node.StartLine
			}
			elidedEnd = ev.node.EndLine
			elidedCount++
			continue
		}
		flushElided()
		if ev.node.Section != lastSection {
			if lastSection != -1 {
				b.WriteByte('\n')
			}
			lastSection = ev.node.Section
		}
		writeAdaptiveBlock(&b, ev.node, ev.matchedLines, ev.score, maxLines)
	}
	flushElided()

	res.Content = strings.TrimRight(b.String(), "\n")
	return res
}

func writeAdaptiveBlock(b *strings.Builder, node Node, matchedLines []int, score *float64, maxLines int) {
	header := fmt.Sprintf("[%s]", node.Type)
	if node.ToolName != "" {
		header = fmt.Sprintf("[%s:%s]", node.Type, node.ToolName)
	}
	ref := FormatLineRef(node.StartLine, node.EndLine)
	if score != nil {
		fmt.Fprintf(b, "%s (%s, score=%.3f)\n", header, ref, *score)
	} else {
		fmt.Fprintf(b, "%s (%s)\n", header, ref)
	}

	if len(matchedLines) > 0 {
		shown := 0
		for _, lineNo := range matchedLines {
			if shown >= maxLines {
				fmt.Fprintf(b, "  ... (%d more matching lines in %s)\n", len(matchedLines)-shown, ref)
				break
			}
			offset := lineNo - node.StartLine
			if offset >= 0 && offset < len(node.Lines) {
				fmt.Fprintf(b, "  %d: %s\n", lineNo, RedactDisplayBlobs(node.Lines[offset]))
				shown++
			}
		}
		return
	}

	limit := min(len(node.Lines), maxLines)
	for i := 0; i < limit; i++ {
		fmt.Fprintf(b, "  %d: %s\n", node.StartLine+i, RedactDisplayBlobs(node.Lines[i]))
	}
	if len(node.Lines) > limit {
		fmt.Fprintf(b, "  ... (%d more lines in %s)\n", len(node.Lines)-limit, ref)
	}
}
