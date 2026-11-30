package query

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func seedCLIVCCDB(t *testing.T) (dataDir, sessionID string) {
	t.Helper()
	dataDir = t.TempDir()
	dbPath := filepath.Join(dataDir, "sessions.db")
	d, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	sessionID = "claude:cli-vcc-test"
	ended := "2026-06-15T10:00:00Z"
	dbtest.SeedSession(t, d, sessionID, "demo", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 2
		s.UserMessageCount = 2
		s.EndedAt = &ended
	})
	d0 := "fix the flaky cache eviction test"
	d1 := "Inspecting cache.go."
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{
			SessionID:    sessionID,
			Ordinal:      0,
			Role:         "user",
			Content:      d0,
			DialogueText: &d0,
		},
		{
			SessionID:    sessionID,
			Ordinal:      1,
			Role:         "assistant",
			Content:      "Inspecting cache.go.\n[Tool: Read]",
			DialogueText: &d1,
			HasToolUse:   true,
			ToolCalls: []db.ToolCall{
				{
					ToolName:      "Read",
					Category:      "Read",
					ToolUseID:     "toolu_cli_1",
					InputJSON:     `{"file_path":"pkg/cache.go"}`,
					ResultContent: "1→package cache\n2→func Evict() {}\n",
				},
			},
		},
	}))
	require.NoError(t, d.Close())
	return dataDir, sessionID
}

func runRootCLI(t *testing.T, dataDir string, args ...string) (string, string, error) {
	t.Helper()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	root := newRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

func TestSessionVCC_ViewReadSearchCompile(t *testing.T) {
	dataDir, sessionID := seedCLIVCCDB(t)

	// 1. view (brief)
	out, _, err := runRootCLI(t, dataDir, "session", "vcc", "view", sessionID, "--json")
	require.NoError(t, err)
	var viewResp vccViewChunkOut
	require.NoError(t, json.Unmarshal([]byte(out), &viewResp))
	assert.Equal(t, sessionID, viewResp.SessionID)
	assert.Equal(t, "brief", viewResp.View)
	assert.Contains(t, viewResp.Content, `* Read "pkg/cache.go" (`)

	reRef := regexp.MustCompile(`\* Read "pkg/cache\.go" \((L[0-9,-]+)\)`)
	m := reRef.FindStringSubmatch(viewResp.Content)
	require.Len(t, m, 2)

	// 2. read canonical ranges
	readOut, _, err := runRootCLI(t, dataDir, "session", "vcc", "read", sessionID, m[1], "--json")
	require.NoError(t, err)
	var readResp vccReadOut
	require.NoError(t, json.Unmarshal([]byte(readOut), &readResp))
	assert.Contains(t, readResp.Content, "file_path: pkg/cache.go")
	assert.Contains(t, readResp.Content, "func Evict() {}")

	// 3. search (hybrid -> automatic keyword fallback in scratch DB)
	searchOut, _, err := runRootCLI(t, dataDir, "session", "vcc", "search", "cache eviction", "--json")
	require.NoError(t, err)
	var searchResp vccSearchOut
	require.NoError(t, json.Unmarshal([]byte(searchOut), &searchResp))
	require.Len(t, searchResp.Results, 1)
	assert.Equal(t, sessionID, searchResp.Results[0].SessionID)
	assert.Contains(t, searchResp.Results[0].Content, "fix the flaky cache eviction test")

	// 4. compile explicit .txt and .min.txt export
	compileDir := t.TempDir()
	_, _, err = runRootCLI(t, dataDir, "session", "vcc", "compile", sessionID, "-o", compileDir)
	require.NoError(t, err)
	fullBytes, err := os.ReadFile(filepath.Join(compileDir, "claude_cli-vcc-test.txt"))
	require.NoError(t, err)
	briefBytes, err := os.ReadFile(filepath.Join(compileDir, "claude_cli-vcc-test.min.txt"))
	require.NoError(t, err)
	assert.Contains(t, string(fullBytes), "func Evict() {}")
	assert.Contains(t, string(briefBytes), `* Read "pkg/cache.go" (`)
}
