package vcc

import (
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/secrets"
)

// Compile lowers an ordered slice of db.Message rows into a canonical VCC Document.
// Line numbers are assigned exactly once per compaction chunk in Full view order.
func Compile(session db.Session, messages []db.Message, revision string, opts CompileOptions) *Document {
	epochs := splitCompactionEpochs(messages)
	totalChunks := len(epochs)
	chunks := make([]Chunk, 0, totalChunks)
	for i, epoch := range epochs {
		chunk := compileEpoch(epoch, i+1, totalChunks, opts)
		chunks = append(chunks, chunk)
	}
	return &Document{
		Session:            session,
		TranscriptRevision: revision,
		Chunks:             chunks,
	}
}

func splitCompactionEpochs(messages []db.Message) [][]db.Message {
	if len(messages) == 0 {
		return [][]db.Message{{}}
	}
	var epochs [][]db.Message
	var current []db.Message
	for _, msg := range messages {
		if msg.IsCompactBoundary && len(current) > 0 {
			epochs = append(epochs, current)
			current = nil
		}
		current = append(current, msg)
	}
	if len(current) > 0 || len(epochs) == 0 {
		epochs = append(epochs, current)
	}
	return epochs
}

func compileEpoch(messages []db.Message, chunkIndex, totalChunks int, opts CompileOptions) Chunk {
	var nodes []Node
	section := 0
	blockIdx := 0

	redactText := func(s string) string {
		if opts.RevealSecrets || s == "" {
			return s
		}
		return secrets.Redact(s)
	}
	redactJSON := func(s string) string {
		if opts.RevealSecrets || s == "" {
			return s
		}
		return secrets.RedactJSON(s)
	}

	emitSeparator := func(ord int) {
		if section > 0 {
			nodes = append(nodes, Node{
				Type:    BlockMeta,
				Ordinal: ord,
				Section: section,
				Lines:   []string{"", SectionSeparator},
			})
		}
	}

	emitHeader := func(ord int, label, role string) {
		nodes = append(nodes, Node{
			Type:    BlockMeta,
			Ordinal: ord,
			Section: section,
			Role:    role,
			Lines:   []string{label, ""},
		})
	}

	startOrd, endOrd := -1, -1
	for _, msg := range messages {
		if startOrd == -1 || msg.Ordinal < startOrd {
			startOrd = msg.Ordinal
		}
		if msg.Ordinal > endOrd {
			endOrd = msg.Ordinal
		}

		if msg.IsCompactBoundary {
			summary := Sanitize(redactText(msg.Content))
			if summary == "" {
				summary = "[compaction boundary]"
			}
			emitSeparator(msg.Ordinal)
			emitHeader(msg.Ordinal, "[compaction]", "system")
			nodes = append(nodes, Node{
				Type:       BlockCompaction,
				Ordinal:    msg.Ordinal,
				Section:    section,
				BlockIdx:   blockIdx,
				Searchable: true,
				Role:       "system",
				Lines:      strings.Split(summary, "\n"),
			})
			blockIdx++
			section++
			continue
		}

		if msg.IsSystem && !opts.IncludeSystem {
			continue
		}
		if msg.IsSidechain && !opts.IncludeSidechain {
			continue
		}

		prose := extractMessageProse(msg)
		prose = Sanitize(redactText(prose))
		thinking := Sanitize(redactText(msg.ThinkingText))

		role := strings.TrimSpace(msg.Role)
		if role == "" {
			role = "assistant"
		}
		label := "[" + role + "]"
		textBlockType := BlockAssistant
		if role == "user" {
			textBlockType = BlockUser
		}

		hasMainSection := prose != "" || thinking != "" || len(msg.ToolCalls) > 0
		if hasMainSection {
			emitSeparator(msg.Ordinal)
			emitHeader(msg.Ordinal, label, role)

			if thinking != "" {
				nodes = append(nodes, Node{
					Type:     BlockMeta,
					Ordinal:  msg.Ordinal,
					Section:  section,
					BlockIdx: blockIdx,
					Role:     role,
					Lines:    []string{">>>thinking"},
				})
				nodes = append(nodes, Node{
					Type:       BlockThinking,
					Ordinal:    msg.Ordinal,
					Section:    section,
					BlockIdx:   blockIdx,
					Searchable: true,
					Role:       role,
					Lines:      strings.Split(thinking, "\n"),
				})
				nodes = append(nodes, Node{
					Type:     BlockMeta,
					Ordinal:  msg.Ordinal,
					Section:  section,
					BlockIdx: blockIdx,
					Role:     role,
					Lines:    []string{"<<<thinking"},
				})
				blockIdx++
			}

			if prose != "" {
				nodes = append(nodes, Node{
					Type:       textBlockType,
					Ordinal:    msg.Ordinal,
					Section:    section,
					BlockIdx:   blockIdx,
					Searchable: true,
					Role:       role,
					Lines:      strings.Split(prose, "\n"),
				})
				blockIdx++
			}

			for i, tc := range msg.ToolCalls {
				callID := tc.ToolUseID
				if callID == "" {
					callID = fmt.Sprintf("ord%d_%d", msg.Ordinal, i)
				}
				redactedInput := redactJSON(tc.InputJSON)
				summary := ToolSummary(tc.ToolName, redactedInput)
				inputLines := FormatInputJSON(redactedInput)

				nodes = append(nodes, Node{
					Type:              BlockMeta,
					Ordinal:           msg.Ordinal,
					Section:           section,
					BlockIdx:          blockIdx,
					Role:              role,
					ToolName:          tc.ToolName,
					ToolUseID:         callID,
					ToolSummary:       summary,
					SubagentSessionID: tc.SubagentSessionID,
					Lines:             []string{fmt.Sprintf(">>>tool_call %s:%s", tc.ToolName, ShortID(callID))},
				})
				if len(inputLines) > 0 {
					nodes = append(nodes, Node{
						Type:              BlockToolCall,
						Ordinal:           msg.Ordinal,
						Section:           section,
						BlockIdx:          blockIdx,
						Searchable:        true,
						Role:              role,
						ToolName:          tc.ToolName,
						ToolUseID:         callID,
						ToolSummary:       summary,
						SubagentSessionID: tc.SubagentSessionID,
						Lines:             inputLines,
					})
				} else {
					// Emit an empty searchable tool_call placeholder so every tool call
					// still has a canonical addressable block.
					nodes = append(nodes, Node{
						Type:              BlockToolCall,
						Ordinal:           msg.Ordinal,
						Section:           section,
						BlockIdx:          blockIdx,
						Searchable:        true,
						Role:              role,
						ToolName:          tc.ToolName,
						ToolUseID:         callID,
						ToolSummary:       summary,
						SubagentSessionID: tc.SubagentSessionID,
						Lines:             []string{"(no arguments)"},
					})
				}
				nodes = append(nodes, Node{
					Type:      BlockMeta,
					Ordinal:   msg.Ordinal,
					Section:   section,
					BlockIdx:  blockIdx,
					Role:      role,
					ToolName:  tc.ToolName,
					ToolUseID: callID,
					Lines:     []string{"<<<tool_call"},
				})
				blockIdx++
			}
			section++
		}

		// Emit paired tool result sections immediately after the assistant turn.
		for i, tc := range msg.ToolCalls {
			resultText, isErr := resolveToolResult(tc)
			resultText = PreprocessToolText(redactText(resultText), tc.ToolName)
			if resultText == "" && !isErr {
				continue
			}
			callID := tc.ToolUseID
			if callID == "" {
				callID = fmt.Sprintf("ord%d_%d", msg.Ordinal, i)
			}
			resRole := "tool"
			resType := BlockToolResult
			if isErr {
				resRole = "tool_error"
				resType = BlockToolError
			}
			emitSeparator(msg.Ordinal)
			emitHeader(msg.Ordinal, fmt.Sprintf("[%s] %s:%s", resRole, tc.ToolName, ShortID(callID)), resRole)
			lines := []string{"[error]"}
			if resultText != "" {
				lines = strings.Split(resultText, "\n")
			}
			nodes = append(nodes, Node{
				Type:              resType,
				Ordinal:           msg.Ordinal,
				Section:           section,
				BlockIdx:          blockIdx,
				Searchable:        true,
				Role:              resRole,
				ToolName:          tc.ToolName,
				ToolUseID:         callID,
				ToolError:         isErr,
				SubagentSessionID: tc.SubagentSessionID,
				Lines:             lines,
			})
			blockIdx++
			section++
		}
	}

	fullLines := assignLineNumbers(nodes)
	if startOrd < 0 {
		startOrd = 0
		endOrd = 0
	}
	return Chunk{
		Index:        chunkIndex,
		TotalChunks:  totalChunks,
		StartOrdinal: startOrd,
		EndOrdinal:   endOrd,
		Nodes:        nodes,
		FullLines:    fullLines,
	}
}

func extractMessageProse(msg db.Message) string {
	if msg.DialogueText != nil {
		return strings.TrimSpace(*msg.DialogueText)
	}
	// Graceful degradation when DialogueText was omitted over remote HTTP/PG.
	return StripInlineBlocks(msg.Content)
}

func resolveToolResult(tc db.ToolCall) (string, bool) {
	isErr := false
	for _, ev := range tc.ResultEvents {
		st := strings.ToLower(strings.TrimSpace(ev.Status))
		if st == "errored" || st == "error" || st == "failed" {
			isErr = true
		}
	}
	if strings.TrimSpace(tc.ResultContent) != "" {
		return tc.ResultContent, isErr
	}
	var parts []string
	for _, ev := range tc.ResultEvents {
		if strings.TrimSpace(ev.Content) != "" {
			parts = append(parts, ev.Content)
		}
	}
	return strings.Join(parts, "\n\n"), isErr
}

// assignLineNumbers performs the single canonical 1-based line assignment over nodes.
func assignLineNumbers(nodes []Node) []string {
	total := 0
	for i := range nodes {
		total += len(nodes[i].Lines)
	}
	full := make([]string, 0, total)
	line := 1
	for i := range nodes {
		n := len(nodes[i].Lines)
		if n == 0 {
			continue
		}
		nodes[i].StartLine = line
		nodes[i].EndLine = line + n - 1
		full = append(full, nodes[i].Lines...)
		line += n
	}
	return full
}
