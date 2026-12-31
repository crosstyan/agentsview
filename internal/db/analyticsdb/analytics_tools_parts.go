package analyticsdb

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

// Increment when the stored ToolAnalyticsRow shape or meaning changes.
const toolsPartsVersion = 3

var (
	toolsPartsReadObserver          func([]string)
	toolsPartsAfterSessionsObserver func()
)

func toolVersions(sessions map[string]toolSessionInfo) map[string]string {
	versions := make(map[string]string, len(sessions))
	for id, session := range sessions {
		versions[id] = session.fingerprint
	}
	return versions
}

func (store *Analytics) toolsFromParts(ctx context.Context, identity string, f db.AnalyticsFilter) (ToolsAnalyticsResponse, error) {
	all := f
	all.From, all.To = "", ""
	sessions, err := toolSessions(ctx, store.Reader(), all, nil, true)
	if err != nil {
		return ToolsAnalyticsResponse{}, err
	}
	if toolsPartsAfterSessionsObserver != nil {
		toolsPartsAfterSessionsObserver()
	}
	key, err := json.Marshal(all, json.Deterministic(true))
	if err != nil {
		return ToolsAnalyticsResponse{}, err
	}
	slot := "tools-parts|" + TrendsTimezoneKey(all) + "|" + string(key)
	version := fmt.Sprintf("%s|%d|%d", identity, toolsPartsVersion, db.CurrentQualitySignalVersion)
	parts := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version)
	var missing []string
	removed := false
	for id := range kept.StaleParts(parts, toolVersions(sessions)) {
		if _, ok := parts[id]; ok {
			delete(parts, id)
			removed = true
		}
		if _, ok := sessions[id]; ok {
			missing = append(missing, id)
		}
	}
	// Only unsaved sessions need a message probe for calls outside their start date.
	if len(missing) > 0 && (f.From != "" || f.To != "") {
		window, err := toolSessions(ctx, store.Reader(), f, missing, false)
		if err != nil {
			return ToolsAnalyticsResponse{}, err
		}
		missing = slices.Collect(maps.Keys(window))
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		var dirty []string
		for _, id := range missing {
			if sessions[id].fingerprint == "" {
				dirty = append(dirty, id)
			}
		}
		if len(dirty) > 0 {
			if err := store.stampToolsSessions(ctx, dirty); err != nil && !errors.Is(err, db.ErrCacheWriteBusy) {
				log.Printf("stamping tool sessions: %v", err)
			}
		}
		if toolsPartsReadObserver != nil {
			toolsPartsReadObserver(missing)
		}
		// Keep each session's version and calls together without pinning the WAL across batches.
		err = db.QueryChunked(missing, func(ids []string) error {
			tx, err := store.BeginReadTx(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			batch, err := toolSessions(ctx, tx, all, ids, true)
			if err != nil {
				return err
			}
			rows, err := toolRowsFor(ctx, tx, all, batch, ids)
			if err != nil {
				return err
			}
			for id, session := range batch {
				sessions[id] = session
				parts[id] = kept.Part[[]ToolAnalyticsRow]{ID: id, Fingerprint: session.fingerprint}
			}
			for _, row := range rows {
				id := row.SessionID
				row.SessionID, row.Agent, row.Project, row.Ordinal = "", "", "", nil
				part := parts[id]
				part.Value = append(part.Value, row)
				parts[id] = part
			}
			return nil
		})
		if err != nil {
			return ToolsAnalyticsResponse{}, err
		}
	}
	if removed || len(missing) > 0 {
		store.saveToolsParts(ctx, all, slot, version, parts)
	}
	var rows []ToolAnalyticsRow
	for _, id := range slices.Sorted(maps.Keys(parts)) {
		for _, row := range parts[id].Value {
			if db.InDateRange(row.Date, f.From, f.To) {
				row.SessionID, row.Agent = id, sessions[id].agent
				rows = append(rows, row)
			}
		}
	}
	return BuildToolsAnalytics(rows), nil
}

func (store *Analytics) saveToolsParts(ctx context.Context, all db.AnalyticsFilter, slot, version string, parts map[string]kept.Part[[]ToolAnalyticsRow]) {
	store.toolsSaveMu.Lock()
	defer store.toolsSaveMu.Unlock()
	sessions, err := toolSessions(ctx, store.Reader(), all, nil, true)
	if err != nil {
		return
	}
	versions := toolVersions(sessions)
	// A concurrent fill may have saved other dates or a newer version of a session.
	merged := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version)
	for id := range kept.StaleParts(merged, versions) {
		delete(merged, id)
		if part, ok := parts[id]; ok && part.Fingerprint != "" && part.Fingerprint == versions[id] {
			merged[id] = part
		}
	}
	kept.SaveParts(&store.TrendsDisk, slot, version, slices.Collect(maps.Values(merged)), func(rows []ToolAnalyticsRow) int64 {
		var size int64
		for _, row := range rows {
			size += int64(32 + len(row.ToolName) + len(row.Category) + len(row.Date))
		}
		return size
	})
}

// stampToolsSessions assigns a fresh token only to selected dirty sessions.
func (store *Analytics) stampToolsSessions(ctx context.Context, ids []string) error {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	tx, release, err := store.BeginCacheWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET tools_generation=lower(hex(randomblob(16))) WHERE id IN (SELECT value FROM json_each(?)) AND tools_generation IS NULL`, string(encoded)); err != nil {
		return err
	}
	return tx.Commit()
}
