package analyticsdb

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/kept"
)

// Increment when the stored ToolAnalyticsRow shape or meaning changes.
const toolsPartsVersion = 3

var (
	toolsPartsReadObserver          func([]string)
	toolsPartsAfterSessionsObserver func()
)

func toolDateFilters(f db.AnalyticsFilter) (all, window db.AnalyticsFilter) {
	all, window = f, f
	all.From, all.To = "", ""
	// Keep rolling ranges reusable across midnight. Include future timestamps
	// in the fill so the saved open end describes the rows actually read.
	if f.To != "" && f.To >= time.Now().In(f.Location()).Format(time.DateOnly) {
		window.To = ""
	}
	return all, window
}

func toolPartCovers(part kept.Part[[]ToolAnalyticsRow], fingerprint, from, to string) bool {
	if fingerprint == "" || part.Fingerprint != fingerprint {
		return false
	}
	start, end, ok := strings.Cut(part.Group, "|")
	return ok && start <= from && (end == "" || to != "" && end >= to)
}

func replaceToolPart(saved, incoming kept.Part[[]ToolAnalyticsRow]) bool {
	from, to, _ := strings.Cut(incoming.Group, "|")
	return incoming.Fingerprint != "" && !toolPartCovers(saved, incoming.Fingerprint, from, to)
}

func toolsToRead(ctx context.Context, q db.SessionExportQuerier, all, f db.AnalyticsFilter, ids []string, parts map[string]kept.Part[[]ToolAnalyticsRow]) (map[string]toolSessionInfo, []string, error) {
	sessions, err := toolSessions(ctx, q, all, ids, true)
	if err != nil {
		return nil, nil, err
	}
	var missing []string
	for id, session := range sessions {
		if !toolPartCovers(parts[id], session.fingerprint, f.From, f.To) {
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

func toolInputs(ctx context.Context, q db.SessionExportQuerier) [3]string {
	common, tools, scope, err := savedPanelTokens(ctx, q, "tools")
	if err != nil || common == "" || tools == "" || scope == "" {
		return [3]string{}
	}
	return [3]string{common, tools, scope}
}

func recheckToolSessions(ctx context.Context, q db.SessionExportQuerier, all, f db.AnalyticsFilter, parts map[string]kept.Part[[]ToolAnalyticsRow], sessions map[string]toolSessionInfo, missing []string, before [3]string) (map[string]toolSessionInfo, []string, error) {
	// Stamping alone doesn't change dashboard inputs. A concurrent sync can
	// move calls between a saved session and one we're about to count.
	if before == [3]string{} || before != toolInputs(ctx, q) {
		return toolsToRead(ctx, q, all, f, nil, parts)
	}
	fresh, ids, err := toolsToRead(ctx, q, all, f, missing, parts)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range missing {
		delete(sessions, id)
	}
	maps.Copy(sessions, fresh)
	return sessions, ids, nil
}

func (store *Analytics) toolsFromParts(ctx context.Context, identity string, f db.AnalyticsFilter) (ToolsAnalyticsResponse, error) {
	all, window := toolDateFilters(f)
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
	sessions, missing, err := toolsToRead(ctx, tx, all, f, nil, parts)
	if err != nil {
		_ = tx.Rollback()
		return ToolsAnalyticsResponse{}, err
	}
	if toolsPartsAfterSessionsObserver != nil {
		toolsPartsAfterSessionsObserver()
	}
	dirty := slices.DeleteFunc(slices.Clone(missing), func(id string) bool { return sessions[id].fingerprint != "" })
	if len(dirty) > 0 {
		before := toolInputs(ctx, tx)
		_ = tx.Rollback()
		if err := store.stampToolsSessions(ctx, dirty); err != nil && !errors.Is(err, db.ErrCacheWriteBusy) {
			log.Printf("stamping tool sessions: %v", err)
		}
		tx, err = store.BeginReadTx(ctx)
		if err != nil {
			return ToolsAnalyticsResponse{}, err
		}
		sessions, missing, err = recheckToolSessions(ctx, tx, all, f, parts, sessions, missing, before)
		if err != nil {
			_ = tx.Rollback()
			return ToolsAnalyticsResponse{}, err
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 && toolsPartsReadObserver != nil {
		toolsPartsReadObserver(missing)
	}
	calls, err := toolRowsFor(ctx, tx, window, f, sessions, missing)
	_ = tx.Rollback()
	if err != nil {
		return ToolsAnalyticsResponse{}, err
	}
	group := window.From + "|" + window.To
	for _, id := range missing {
		parts[id] = kept.Part[[]ToolAnalyticsRow]{ID: id, Fingerprint: sessions[id].fingerprint, Group: group}
	}
	for _, row := range calls {
		id := row.SessionID
		row.SessionID, row.Agent, row.Project, row.Ordinal = "", "", "", nil
		part := parts[id]
		part.Value = append(part.Value, row)
		parts[id] = part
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
		if part := parts[id]; replaceToolPart(merged[id], part) {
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
