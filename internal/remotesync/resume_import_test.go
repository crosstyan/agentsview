package remotesync

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func writeMirrorRollout(t *testing.T, root, id, prompt string, stamp time.Time) {
	t.Helper()
	path := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+id+".jsonl")
	body := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, "/work", "", "2026-09-03T10:00:00Z"),
		testjsonl.CodexMsgJSON("user", prompt, "2026-09-03T10:00:01Z"),
	)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	require.NoError(t, os.Chtimes(path, stamp, stamp))
}

func TestHTTPResumeImport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		existingMirror bool
		seededPairs    int
		full           FullImportReason
	}{
		{"bootstrap", false, 0, ""},
		{"downloads", true, 0, ""},
		{"upgrade", true, 60, ""},
		{"overflow", true, 60, FullImportJournalOverflow},
		{"explicit", true, 60, FullImportExplicit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			remote := newMirrorTestRemote(t)
			root := filepath.Join(t.TempDir(), "sessions")
			require.NoError(t, os.MkdirAll(root, 0o755))
			remote.targets.Dirs[parser.AgentCodex] = []string{root}
			database, hs := newMirrorSync(t, remote, t.TempDir())
			write := func(start, end int) {
				t.Helper()
				stamp := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC)
				for i := start; i < end; i++ {
					remote.writeSession(t, fmt.Sprintf("chat-%d.jsonl", i), stamp, "hello")
					writeMirrorRollout(t, root, fmt.Sprintf("019f0000-0000-7000-8000-%012d", i), "hello", stamp)
				}
			}
			if tc.existingMirror {
				if tc.seededPairs == 0 {
					remote.writeSession(t, "existing.jsonl", time.Now(), "existing")
				}
				write(0, tc.seededPairs)
				_, err := hs.Run(t.Context())
				require.NoError(t, err)
			}
			if tc.seededPairs > 0 && tc.full == "" {
				require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), hs.Host, 289))
				_, err := database.Writer().Exec(t.Context(), "UPDATE sessions SET data_version = 289")
				require.NoError(t, err)
			}
			write(tc.seededPairs, 60)
			if tc.full == FullImportJournalOverflow {
				require.NoError(t, replaceMirrorChangeJournal(mirrorJournalPath(MirrorDir(hs.DataDir, hs.Host)), overflowMirrorChangeJournal()))
			}
			hs.Full = tc.full == FullImportExplicit
			interruptImport(t, hs, 110)
			hs.Full = false
			want := 120
			if tc.full == FullImportJournalOverflow {
				remote.writeSession(t, "new.jsonl", time.Now(), "arrived between attempts")
				want++
			}
			stats, err := hs.Run(t.Context())
			require.NoError(t, err)
			assert.GreaterOrEqual(t, stats.Skipped, 100)
			assert.Equal(t, want, stats.Skipped+stats.SessionsSynced)
			assert.NoFileExists(t, mirrorJournalPath(MirrorDir(hs.DataDir, hs.Host)))
			cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
			require.NoError(t, err)
			assert.Empty(t, cache)
			var current int
			require.NoError(t, database.Reader().QueryRow(t.Context(),
				"SELECT count(*) FROM sessions WHERE data_version = ? AND id != 'devbox~existing'", db.CurrentDataVersion()).Scan(&current))
			assert.Equal(t, want, current)
		})
	}
}

func TestHTTPResumeFailedCodexReplacement(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	root := t.TempDir()
	remote.targets.Dirs[parser.AgentCodex] = []string{root}
	const id = "019f0000-0000-7000-8000-000000000009"
	stamp := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC)
	writeMirrorRollout(t, root, id, "original", stamp)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	_, err = database.Writer().Exec(t.Context(), `CREATE TRIGGER fail_message BEFORE INSERT ON messages
		BEGIN SELECT RAISE(ABORT, 'message write failed'); END`)
	require.NoError(t, err)
	writeMirrorRollout(t, root, id, "modified", stamp.Add(time.Second))
	stats, err := hs.Run(t.Context())
	require.True(t, err != nil || stats.Failed > 0)
	_, err = database.Writer().Exec(t.Context(), "DROP TRIGGER fail_message")
	require.NoError(t, err)
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	messages, err := database.GetAllMessages(t.Context(), "devbox~codex:"+id)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "modified", messages[0].Content)
}

func interruptImport(t *testing.T, hs RemoteSync, after int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hs.Progress = func(p syncpkg.Progress) {
		if p.SessionsDone >= after {
			cancel()
		}
	}
	_, err := hs.Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestHTTPResumeChangedInput(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"updated output", "late output", "continuation"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			remote := newMirrorTestRemote(t)
			write := func(rel, body string) {
				t.Helper()
				path := filepath.Join(remote.dir, "project", rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			}
			const output = "owner/tool-results/result.txt"
			const sibling = "parent-b/subagents/agent-reviewer.jsonl"
			continuation := testjsonl.NewSessionBuilder().AddClaudeUser("2026-08-05T03:42:00Z", "Continue")
			if name == "continuation" {
				write("parent-a/subagents/agent-reviewer.jsonl", testjsonl.NewSessionBuilder().
					AddClaudeUser("2026-08-05T03:40:00Z", "Review the proposed changes to the project").
					AddClaudeAssistant("2026-08-05T03:41:00Z", "Looking through the changes now").String())
				write(sibling, continuation.String())
			} else {
				notice := "<persisted-output>\nFull output saved to: " + filepath.Join(remote.dir, "project", output) + "\n</persisted-output>"
				body := testjsonl.JoinJSONL(
					testjsonl.ClaudeUserJSON("Run the tests", "2026-04-01T00:00:00Z"),
					testjsonl.ClaudeAssistantJSON([]map[string]any{{
						"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]string{"command": "make test"},
					}}, "2026-04-01T00:00:01Z"),
					testjsonl.ClaudeToolResultUserJSON("t1", notice, "2026-04-01T00:00:02Z"),
				)
				if name == "late output" {
					body += testjsonl.ClaudeToolResultUserJSON("t1", "Finished", "2026-04-01T00:00:03Z") + "\n"
				} else {
					write(output, "first")
				}
				write("owner.jsonl", body)
			}
			database, hs := newMirrorSync(t, remote, t.TempDir())
			// Fill a batch so its progress is committed before cancellation.
			for i := range 99 {
				remote.writeSession(t, fmt.Sprintf("other-%d.jsonl", i), time.Now(), "other")
			}
			hs.Full = true
			interruptImport(t, hs, 100)
			cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
			require.NoError(t, err)
			require.Len(t, cache, 100)
			if name == "continuation" {
				write(sibling, continuation.AddClaudeAssistant("2026-08-05T03:43:00Z", "Done").String())
			} else {
				write(output, "complete output")
			}
			hs.Full = false
			_, err = hs.Run(t.Context())
			require.NoError(t, err)
			if name == "continuation" {
				messages, err := database.GetAllMessages(t.Context(), "devbox~agent-reviewer")
				require.NoError(t, err)
				require.Len(t, messages, 4)
				assert.Equal(t, "Done", messages[3].Content)
				return
			}
			messages, err := database.GetMessages(t.Context(), "devbox~owner", 0, 10, true)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Len(t, messages[1].ToolCalls, 1)
			call := messages[1].ToolCalls[0]
			require.NotEmpty(t, call.ResultEvents)
			assert.Equal(t, "complete output", call.ResultEvents[0].Content)
		})
	}
}

func TestHTTPResumeCodexIndexAppend(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	index := filepath.Join(home, parser.CodexSessionIndexFilename)
	var titles strings.Builder
	add := func(i int) {
		t.Helper()
		id := fmt.Sprintf("019f0000-0000-7000-8000-%012d", i)
		writeMirrorRollout(t, root, id, "hello", time.Now())
		fmt.Fprintf(&titles, `{"id":"%s","thread_name":"Chat %d"}`+"\n", id, i)
	}
	for i := range 100 {
		add(i)
	}
	require.NoError(t, os.WriteFile(index, []byte(titles.String()), 0o600))
	var err error
	remote.targets, err = ResolveTargets(t.Context(), config.Config{
		AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {root}},
		ProviderMetadata: map[parser.AgentType]map[string][]string{parser.AgentCodex: {root: {home}}},
	})
	require.NoError(t, err)
	_, hs := newMirrorSync(t, remote, t.TempDir())
	interruptImport(t, hs, 100)
	add(100)
	require.NoError(t, os.WriteFile(index, []byte(titles.String()), 0o600))
	remote.deltaStatus = http.StatusInternalServerError
	_, err = hs.Run(t.Context())
	require.Error(t, err)
	remote.deltaStatus = 0
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 100, stats.Skipped)
	assert.Equal(t, 1, stats.SessionsSynced)
}

func TestHTTPResumeAfterMetadataDeletion(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	for i := range 99 {
		remote.writeSession(t, fmt.Sprintf("chat-%d.jsonl", i), time.Now(), "hello")
	}
	dir := filepath.Join(remote.dir, "project", "parent", "subagents")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := testjsonl.NewSessionBuilder().AddClaudeUser("2026-08-05T03:40:00Z", "Review").String()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agent-reviewer.jsonl"), []byte(body), 0o600))
	meta := filepath.Join(dir, "agent-reviewer.meta.json")
	require.NoError(t, os.WriteFile(meta, []byte(`{"description":"Review title"}`), 0o600))
	database, hs := newMirrorSync(t, remote, t.TempDir())
	hs.Full = true
	interruptImport(t, hs, 100)
	title, _, err := database.GetSessionName(t.Context(), "devbox~agent-reviewer")
	require.NoError(t, err)
	require.Equal(t, "Review title", title)
	require.NoError(t, os.Remove(meta))
	hs.Full = false
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 99, stats.Skipped)
	assert.Equal(t, 1, stats.SessionsSynced)
	title, found, err := database.GetSessionName(t.Context(), "devbox~agent-reviewer")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Empty(t, title)
}
