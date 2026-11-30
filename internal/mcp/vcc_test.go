package mcp

import (
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func seedVCCSession(t *testing.T, d *archivedb.DB, id, project string) {
	t.Helper()
	ended := "2024-06-15T10:00:00Z"
	dbtest.SeedSession(t, d, id, project, func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 4
		s.UserMessageCount = 2
		s.EndedAt = &ended
	})
	dialogue0 := "inspect cache locking in store.go"
	dialogue1 := "Reading store.go now."
	dialogue3 := "Applying the mutex fix."
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{
			SessionID:    id,
			Ordinal:      0,
			Role:         "user",
			Content:      dialogue0,
			DialogueText: &dialogue0,
		},
		{
			SessionID:    id,
			Ordinal:      1,
			Role:         "assistant",
			Content:      "[Thinking]\nVerify deadlock ordering\n[/Thinking]\nReading store.go now.\n[Tool: Read]",
			DialogueText: &dialogue1,
			ThinkingText: "Verify deadlock ordering",
			HasThinking:  true,
			HasToolUse:   true,
			ToolCalls: []db.ToolCall{
				{
					ToolName:      "Read",
					Category:      "Read",
					ToolUseID:     "toolu_mcp_read_1",
					InputJSON:     `{"file_path":"internal/store.go"}`,
					ResultContent: "1→package store\n2→var lock sync.RWMutex\n",
				},
			},
		},
		{
			SessionID:         id,
			Ordinal:           2,
			Role:              "assistant",
			Content:           "Compacted summary: store.go uses sync.RWMutex",
			IsSystem:          true,
			IsCompactBoundary: true,
		},
		{
			SessionID:    id,
			Ordinal:      3,
			Role:         "assistant",
			Content:      dialogue3,
			DialogueText: &dialogue3,
		},
	}))
}

func TestVCCMCPTools_ViewReadAndAdaptiveSearch(t *testing.T) {
	ts, d := newTestToolset(t)
	seedVCCSession(t, d, "vcc-sess-1", "my-repo")

	// 1. Default get_vcc_view returns latest compaction chunk (chunk 2 of 2).
	_, viewOut, err := ts.getVCCView(t.Context(), nil, getVCCViewIn{
		SessionID: "vcc-sess-1",
	})
	require.NoError(t, err)
	assert.Equal(t, "vcc-sess-1", viewOut.SessionID)
	assert.Equal(t, "brief", viewOut.View)
	assert.Equal(t, 2, viewOut.Chunk)
	assert.Equal(t, 2, viewOut.TotalChunks)
	assert.Contains(t, viewOut.Content, "[compaction] summary")
	assert.Contains(t, viewOut.Content, "Applying the mutex fix.")

	// 2. Chunk 1 brief view emits paired tool line refs; read_vcc_lines dereferences them.
	_, c1Out, err := ts.getVCCView(t.Context(), nil, getVCCViewIn{
		SessionID: "vcc-sess-1",
		Chunk:     1,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, c1Out.Chunk)
	assert.Contains(t, c1Out.Content, `* Read "internal/store.go" (`)
	reRef := regexp.MustCompile(`\* Read "internal/store\.go" \((L[0-9,-]+)\)`)
	m := reRef.FindStringSubmatch(c1Out.Content)
	require.Len(t, m, 2)

	_, readOut, err := ts.readVCCLines(t.Context(), nil, readVCCLinesIn{
		SessionID: "vcc-sess-1",
		Chunk:     1,
		Ranges:    m[1],
	})
	require.NoError(t, err)
	assert.Contains(t, readOut.Content, "file_path: internal/store.go")
	assert.Contains(t, readOut.Content, "var lock sync.RWMutex")

	// 3. search_vcc_adaptive defaults to hybrid (failing open to hybrid_keyword when no vector index).
	_, searchOut, err := ts.searchVCCAdaptive(t.Context(), nil, searchVCCAdaptiveIn{
		Query:         "cache locking",
		IncludeActive: true,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, searchOut.EffectiveMode)
	require.NotEmpty(t, searchOut.Results)
	assert.Equal(t, "vcc-sess-1", searchOut.Results[0].SessionID)
	assert.Contains(t, searchOut.Results[0].Content, "inspect cache locking in store.go")

	// 4. search_vcc_adaptive regex mode scoped to thinking.
	_, thinkOut, err := ts.searchVCCAdaptive(t.Context(), nil, searchVCCAdaptiveIn{
		SessionID: "vcc-sess-1",
		Query:     "deadlock",
		Mode:      "regex",
		Sources:   []string{"thinking"},
	})
	require.NoError(t, err)
	require.Len(t, thinkOut.Results, 1)
	assert.Equal(t, 1, thinkOut.Results[0].Chunk)
	assert.Contains(t, thinkOut.Results[0].Content, "[thinking]")
	assert.Contains(t, thinkOut.Results[0].Content, "Verify deadlock ordering")
}

func TestVCCMCPTools_EndToEndInMemoryClient(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedVCCSession(t, d, "vcc-e2e-1", "my-repo")
	srv := newServer(ServeOptions{
		Service: service.NewDirectBackend(d, nil),
		Now:     func() time.Time { return fixedNow },
	})
	ss, cs := newInMemoryPair(t, srv)
	t.Cleanup(func() {
		require.NoError(t, cs.Close())
		require.NoError(t, ss.Wait())
	})

	res, err := cs.CallTool(t.Context(), callParams(ToolGetVCCView, map[string]any{
		"session_id": "vcc-e2e-1",
		"chunk":      1,
	}))
	require.NoError(t, err)
	assert.False(t, res.IsError)
}
