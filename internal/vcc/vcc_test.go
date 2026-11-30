package vcc

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func strPtr(s string) *string { return &s }

func sampleSession() db.Session {
	return db.Session{
		ID:      "claude:test-session-1",
		Agent:   "claude",
		Project: "demo-repo",
	}
}

func sampleMessages() []db.Message {
	return []db.Message{
		{
			Ordinal:      0,
			Role:         "user",
			Content:      "please inspect auth.go and fix the race",
			DialogueText: strPtr("please inspect auth.go and fix the race"),
		},
		{
			Ordinal:      1,
			Role:         "assistant",
			Content:      "[Thinking]\nCheck mutex lock ordering.\n[/Thinking]\nI will read auth.go first.\n[Tool: Read]",
			DialogueText: strPtr("I will read auth.go first."),
			ThinkingText: "Check mutex lock ordering.",
			HasThinking:  true,
			HasToolUse:   true,
			ToolCalls: []db.ToolCall{
				{
					ToolName:      "Read",
					Category:      "Read",
					ToolUseID:     "toolu_abc123456",
					InputJSON:     `{"file_path":"src/auth.go","limit":50}`,
					ResultContent: "     1→package auth\n     2→var mu sync.Mutex\n",
				},
			},
		},
		{
			Ordinal:           2,
			Role:              "assistant",
			Content:           "Summary of earlier work:\nInvestigated mutex ordering in auth.go.",
			IsSystem:          true,
			IsCompactBoundary: true,
		},
		{
			Ordinal:      3,
			Role:         "user",
			Content:      "now run go test",
			DialogueText: strPtr("now run go test"),
		},
		{
			Ordinal:      4,
			Role:         "assistant",
			Content:      "Running tests.\n[Tool: Bash]",
			DialogueText: strPtr("Running tests."),
			HasToolUse:   true,
			ToolCalls: []db.ToolCall{
				{
					ToolName:      "Bash",
					Category:      "Bash",
					ToolUseID:     "toolu_def789012",
					InputJSON:     `{"command":"go test ./...","description":"run unit tests"}`,
					ResultContent: "FAIL: TestRace (0.02s)\n",
					ResultEvents: []db.ToolResultEvent{
						{Status: "errored", Content: "FAIL: TestRace (0.02s)\n"},
					},
				},
			},
		},
	}
}

func TestCompileAndCanonicalCoordinates(t *testing.T) {
	doc := Compile(sampleSession(), sampleMessages(), "rev-42", CompileOptions{})
	require.Equal(t, 2, doc.TotalChunks(), "compaction boundary should split into 2 chunks")

	// Chunk 1: pre-compaction turns.
	c1, err := doc.ChunkByNumber(1)
	require.NoError(t, err)
	assert.Equal(t, 1, c1.Index)
	assert.Equal(t, 2, c1.TotalChunks)

	// Verify canonical line-number invariant: every node's [StartLine, EndLine]
	// must slice Chunk.FullLines to node.Lines verbatim.
	for _, chunk := range doc.Chunks {
		for _, node := range chunk.Nodes {
			if len(node.Lines) == 0 {
				continue
			}
			require.GreaterOrEqual(t, node.StartLine, 1)
			require.LessOrEqual(t, node.EndLine, len(chunk.FullLines))
			assert.Equal(t, node.Lines, chunk.FullLines[node.StartLine-1:node.EndLine],
				"node %s (%d-%d) must match FullLines exactly", node.Type, node.StartLine, node.EndLine)
		}
	}

	// Verify Claude Read `digits→` prefix was stripped in chunk 1 tool_result.
	full1 := RenderFull(c1, false)
	assert.Contains(t, full1, "package auth")
	assert.NotContains(t, full1, "1→package auth")

	// Verify Brief view emits paired call+result line ref and dereferencing it
	// yields the exact tool call and tool result lines.
	brief1 := RenderBrief(doc, c1, BriefOptions{})
	assert.Contains(t, brief1, `* Read "src/auth.go" (`)
	assert.Contains(t, brief1, `* thinking (`)

	reRef := regexp.MustCompile(`\* Read "src/auth\.go" \((L[0-9,-]+)\)`)
	m := reRef.FindStringSubmatch(brief1)
	require.Len(t, m, 2, "expected paired line ref in brief view:\n%s", brief1)

	ranges, err := ParseLineRanges(m[1])
	require.NoError(t, err)
	require.Len(t, ranges, 2, "expected call range and result range")

	readRes, err := ReadRanges(c1, ranges, 0)
	require.NoError(t, err)
	assert.Contains(t, readRes.Content, "file_path: src/auth.go")
	assert.Contains(t, readRes.Content, "package auth")

	// Chunk 2 (latest): starts with compaction boundary and shows errored Bash tool.
	latest, err := doc.ChunkByNumber(0)
	require.NoError(t, err)
	assert.Equal(t, 2, latest.Index)
	brief2 := RenderBrief(doc, latest, BriefOptions{})
	assert.Contains(t, brief2, "[compaction] summary (2 lines,")
	assert.Contains(t, brief2, `* Bash "run unit tests" [error] (`)
}

func TestRenderAdaptiveRegexAndHybridPredicates(t *testing.T) {
	doc := Compile(sampleSession(), sampleMessages(), "rev-42", CompileOptions{})
	c1, err := doc.ChunkByNumber(1)
	require.NoError(t, err)

	// Regex predicate scoped to thinking.
	re := regexp.MustCompile(`mutex`)
	resThinking := RenderAdaptive(doc, c1, RegexPredicate(re, []string{"thinking"}), AdaptiveOptions{
		Modality: ModalityDocument,
	})
	require.Equal(t, 1, resThinking.MatchedBlocks)
	assert.Equal(t, BlockThinking, resThinking.Matches[0].BlockType)
	assert.Contains(t, resThinking.Content, "[thinking] (")
	assert.Contains(t, resThinking.Content, "Check mutex lock ordering.")

	// Verify adaptive ref dereferences cleanly into Full view.
	ranges, err := ParseLineRanges(resThinking.Matches[0].Ref)
	require.NoError(t, err)
	readRes, err := ReadRanges(c1, ranges, 0)
	require.NoError(t, err)
	assert.Contains(t, readRes.Content, "Check mutex lock ordering.")

	// Hybrid ContentMatch predicate (agentsview semantic/hybrid ordinal_range + score).
	score := 0.875
	hybridMatches := []db.ContentMatch{
		{
			SessionID:    doc.Session.ID,
			Ordinal:      1,
			OrdinalRange: [2]int{1, 1},
			Location:     "message",
			Score:        &score,
		},
	}
	resHybrid := RenderAdaptive(doc, c1, MatchPredicate(hybridMatches), AdaptiveOptions{
		Modality: ModalityIndex,
	})
	require.Equal(t, 1, resHybrid.MatchedBlocks)
	assert.Equal(t, BlockAssistant, resHybrid.Matches[0].BlockType)
	require.NotNil(t, resHybrid.Matches[0].Score)
	assert.InDelta(t, 0.875, *resHybrid.Matches[0].Score, 1e-6)
	assert.Contains(t, resHybrid.Content, "score=0.875")
	assert.Contains(t, resHybrid.Content, "I will read auth.go first.")
}

func TestSecretRedactionConsistentAcrossViews(t *testing.T) {
	secretToken := "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
	msgs := []db.Message{
		{
			Ordinal:      0,
			Role:         "user",
			Content:      "token=" + secretToken,
			DialogueText: strPtr("token=" + secretToken),
		},
	}
	redactedDoc := Compile(sampleSession(), msgs, "rev-1", CompileOptions{RevealSecrets: false})
	c, err := redactedDoc.ChunkByNumber(0)
	require.NoError(t, err)
	assert.NotContains(t, RenderFull(c, false), secretToken)
	assert.NotContains(t, RenderBrief(redactedDoc, c, BriefOptions{}), secretToken)

	revealedDoc := Compile(sampleSession(), msgs, "rev-1", CompileOptions{RevealSecrets: true})
	cRev, err := revealedDoc.ChunkByNumber(0)
	require.NoError(t, err)
	assert.Contains(t, RenderFull(cRev, false), secretToken)
}

func TestStripInlineBlocksFallbackWhenDialogueNil(t *testing.T) {
	msgs := []db.Message{
		{
			Ordinal:      0,
			Role:         "assistant",
			Content:      "[Thinking]\ninternal thought\n[/Thinking]\nHere is the answer.\n[Tool: Read]",
			DialogueText: nil, // simulates remote HTTP response where DialogueText is json:"-"
			ThinkingText: "internal thought",
			ToolCalls: []db.ToolCall{
				{ToolName: "Read", ToolUseID: "t1", InputJSON: `{"file_path":"a.go"}`},
			},
		},
	}
	doc := Compile(sampleSession(), msgs, "rev-remote", CompileOptions{})
	c, err := doc.ChunkByNumber(0)
	require.NoError(t, err)
	brief := RenderBrief(doc, c, BriefOptions{})
	assert.Contains(t, brief, "Here is the answer.")
	assert.NotContains(t, brief, "[Thinking]")
	assert.NotContains(t, brief, "[Tool: Read]")
	assert.Contains(t, brief, `* Read "a.go" (`)
}

func TestParseLineRangesAndSliceLines(t *testing.T) {
	ranges, err := ParseLineRanges("L18-20, 23-40, 5")
	require.NoError(t, err)
	assert.Equal(t, []LineRange{{Start: 18, End: 20}, {Start: 23, End: 40}, {Start: 5, End: 5}}, ranges)

	_, err = ParseLineRanges("20-10")
	assert.Error(t, err)

	text := "line1\nline2\nline3\nline4"
	page1, trunc, next := SliceLines(text, 1, 12)
	assert.True(t, trunc)
	assert.Equal(t, "line1\nline2", page1)
	assert.Equal(t, 3, next)

	page2, trunc2, next2 := SliceLines(text, next, 100)
	assert.False(t, trunc2)
	assert.Equal(t, "line3\nline4", page2)
	assert.Equal(t, 0, next2)
}
