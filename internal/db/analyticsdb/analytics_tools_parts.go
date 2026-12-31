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

func toolsToRead(ctx context.Context, q db.SessionExportQuerier, f db.AnalyticsFilter, parts map[string]kept.Part[[]ToolAnalyticsRow]) (map[string]toolSessionInfo, []string, error) {
	all := f
	all.From, all.To = "", ""
	sessions, err := toolSessions(ctx, q, all, nil, true)
	if err != nil {
		return nil, nil, err
	}
	var missing []string
	for id, session := range sessions {
		if session.fingerprint == "" || parts[id].Fingerprint != session.fingerprint {
			missing = append(missing, id)
		}
	}
	// Only unsaved sessions need a message probe for calls outside their start date.
	if len(missing) > 0 && (f.From != "" || f.To != "") {
		window, err := toolSessions(ctx, q, f, missing, false)
		if err != nil {
			return nil, nil, err
		}
		missing = slices.Collect(maps.Keys(window))
	}
	return sessions, missing, nil
}

func (store *Analytics) toolsFromParts(ctx context.Context, identity string, f db.AnalyticsFilter) (ToolsAnalyticsResponse, error) {
	all := f
	all.From, all.To = "", ""
	key, err := json.Marshal(all, json.Deterministic(true))
	if err != nil {
		return ToolsAnalyticsResponse{}, err
	}
	slot := "tools-parts|" + TrendsTimezoneKey(all) + "|" + string(key)
	version := fmt.Sprintf("%s|%d|%d", identity, toolsPartsVersion, db.CurrentQualitySignalVersion)
	parts := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version)
	tx, err := store.BeginReadTx(ctx)
	if err != nil {
		return ToolsAnalyticsResponse{}, err
	}
	sessions, missing, err := toolsToRead(ctx, tx, f, parts)
	_ = tx.Rollback()
	if err != nil {
		return ToolsAnalyticsResponse{}, err
	}
	if toolsPartsAfterSessionsObserver != nil {
		toolsPartsAfterSessionsObserver()
	}
	if len(missing) > 0 {
		dirty := slices.DeleteFunc(missing, func(id string) bool { return sessions[id].fingerprint != "" })
		if len(dirty) > 0 {
			if err := store.stampToolsSessions(ctx, dirty); err != nil && !errors.Is(err, db.ErrCacheWriteBusy) {
				log.Printf("stamping tool sessions: %v", err)
			}
		}
		// Recheck saved counts in the same snapshot as every batch of calls.
		tx, err = store.BeginReadTx(ctx)
		if err != nil {
			return ToolsAnalyticsResponse{}, err
		}
		sessions, missing, err = toolsToRead(ctx, tx, f, parts)
		if err != nil {
			_ = tx.Rollback()
			return ToolsAnalyticsResponse{}, err
		}
		slices.Sort(missing)
		if toolsPartsReadObserver != nil {
			toolsPartsReadObserver(missing)
		}
		calls, err := toolRowsFor(ctx, tx, all, sessions, missing)
		_ = tx.Rollback()
		if err != nil {
			return ToolsAnalyticsResponse{}, err
		}
		for _, id := range missing {
			parts[id] = kept.Part[[]ToolAnalyticsRow]{ID: id, Fingerprint: sessions[id].fingerprint}
		}
		for _, row := range calls {
			id := row.SessionID
			row.SessionID, row.Agent, row.Project, row.Ordinal = "", "", "", nil
			part := parts[id]
			part.Value = append(part.Value, row)
			parts[id] = part
		}
	}
	var removed []string
	for id, part := range parts {
		session, ok := sessions[id]
		if !ok || session.fingerprint != part.Fingerprint {
			delete(parts, id)
			if !ok {
				removed = append(removed, id)
			}
		}
	}
	if len(removed) > 0 || len(missing) > 0 {
		store.saveToolsParts(slot, version, parts, removed, missing)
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

func (store *Analytics) saveToolsParts(slot, version string, parts map[string]kept.Part[[]ToolAnalyticsRow], removed, refreshed []string) {
	store.toolsSaveMu.Lock()
	defer store.toolsSaveMu.Unlock()
	// Leave other fills intact. Every load validates the saved versions before reuse.
	merged := kept.LoadParts[[]ToolAnalyticsRow](&store.TrendsDisk, slot, version)
	for _, id := range removed {
		delete(merged, id)
	}
	for _, id := range refreshed {
		if part := parts[id]; part.Fingerprint != "" {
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
