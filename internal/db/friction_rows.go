package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/timeutil"
)

// FrictionFinding is one persisted friction detection. Rows
// are derived from the session's stored messages and replaced per
// session; natural coordinates let them survive the resync orphan copy.
type FrictionFinding struct {
	SessionID      string
	Kind           string
	Detector       string
	MessageOrdinal *int
	CallIndex      *int
	ToolName       string
	Label          string
	Text           string
	Evidence       string
	Title          string
	Fingerprint    string
	ErrorGroupKey  *string
	OccurredAt     *time.Time
	Seq            int
	RulesVersion   string
	// Retry is resolved on the findings read path from archived tool results.
	Retry *FrictionRetry
}

// Masked returns the finding with detected secrets in its text masked, for
// display. The stored text stays as it is, because fingerprints come from it.
func (f FrictionFinding) Masked() FrictionFinding {
	f.Text = secrets.Redact(f.Text)
	f.Evidence = secrets.Redact(f.Evidence)
	f.Title = secrets.Redact(f.Title)
	return f
}

// FrictionRetry is the first later, explicitly successful same-input call
// in the finding's session.
type FrictionRetry struct {
	MessageOrdinal int `json:"message_ordinal"`
	CallIndex      int `json:"call_index"`
}

// SessionFrictionUpdate is a session's complete friction output. It rides
// on SessionSignalUpdate so every signal write path persists it in the
// same transaction. A nil *SessionFrictionUpdate leaves stored friction
// untouched.
type SessionFrictionUpdate struct {
	Findings     []FrictionFinding
	RulesVersion string
	Hash         string
}

// FrictionHash is the canonical change fingerprint stored in
// sessions.friction_hash and folded into the PG push fingerprint.
// Findings must be in seq order. The field order is part of the storage
// contract, so changing it re-pushes every session.
func FrictionHash(
	findings []FrictionFinding, rulesVersion string,
) string {
	h := sha256.New()
	buf := make([]byte, 0, 256)
	write := func(f string) {
		buf = strconv.AppendInt(buf[:0], int64(len(f)), 10)
		buf = append(buf, ':')
		buf = append(buf, f...)
		h.Write(buf)
	}
	write("friction-hash-v1")
	write(rulesVersion)
	write(strconv.Itoa(len(findings)))
	for _, f := range findings {
		write(f.Kind)
		write(f.Detector)
		write(optFrictionInt(f.MessageOrdinal))
		write(optFrictionInt(f.CallIndex))
		write(f.ToolName)
		write(f.Label)
		write(f.Text)
		write(f.Evidence)
		write(f.Title)
		write(f.Fingerprint)
		write(formatFrictionTime(f.OccurredAt))
		write(strconv.Itoa(f.Seq))
	}
	// Keep legacy fingerprints for rows without a group key. The numbered
	// extension distinguishes a missing key from one on a neighboring finding.
	for i, f := range findings {
		if f.ErrorGroupKey != nil {
			write("error-group")
			write(strconv.Itoa(i))
			write(*f.ErrorGroupKey)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func optFrictionInt(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

// formatFrictionTime is the single text form used for occurred_at in
// SQLite and in FrictionHash, so a recompute from stored rows matches.
func formatFrictionTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func frictionTimeArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatFrictionTime(t)
}

// ReplaceSessionFrictionTx deletes a session's findings, inserts
// the new set, and stamps the sessions summary columns. Caller owns the
// lock and transaction lifecycle.
func ReplaceSessionFrictionTx(
	tx transactionQueries, sessionID string, u SessionFrictionUpdate,
) error {
	changed, err := replaceSessionFrictionRowsTx(tx, sessionID, u)
	if err != nil || !changed {
		return err
	}
	if _, err := tx.Exec(`
		UPDATE sessions
		SET friction_count = ?,
		    friction_rules_version = ?,
		    friction_hash = ?,
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`,
		len(u.Findings), u.RulesVersion, u.Hash, sessionID,
	); err != nil {
		return fmt.Errorf("updating session friction columns %s: %w", sessionID, err)
	}
	return nil
}

// replaceSessionFrictionRowsTx replaces a session's finding rows and reports
// whether they changed; the caller stamps the sessions summary columns.
func replaceSessionFrictionRowsTx(
	tx transactionQueries, sessionID string, u SessionFrictionUpdate,
) (bool, error) {
	var storedCount int
	var storedVersion, storedHash string
	if err := tx.QueryRow(`
		SELECT friction_count, friction_rules_version, friction_hash
		FROM sessions WHERE id = ?`, sessionID,
	).Scan(&storedCount, &storedVersion, &storedHash); err != nil {
		return false, fmt.Errorf("checking session friction %s: %w", sessionID, err)
	}
	if storedCount == len(u.Findings) && storedVersion == u.RulesVersion && storedHash == u.Hash {
		return false, nil
	}
	// A session that stored no findings has no rows to delete, which saves
	// a statement per session on bulk imports.
	if storedCount > 0 {
		if _, err := tx.Exec(
			"DELETE FROM friction_findings WHERE session_id = ?", sessionID,
		); err != nil {
			return false, fmt.Errorf("deleting friction findings for %s: %w", sessionID, err)
		}
	}
	// Keep each statement below SQLite's historical 999-variable limit.
	const columns, rowsPerStmt = 15, 999 / 15
	sessionArg, rulesArg := any(sessionID), any(u.RulesVersion)
	for start := 0; start < len(u.Findings); start += rowsPerStmt {
		batch := u.Findings[start:min(start+rowsPerStmt, len(u.Findings))]
		args := make([]any, 0, len(batch)*columns)
		for i := range batch {
			f := &batch[i]
			args = append(args,
				sessionArg, f.Kind, f.Detector, f.MessageOrdinal, f.CallIndex,
				f.ToolName, f.Label, f.Text, f.Evidence, f.Title, f.Fingerprint,
				frictionTimeArg(f.OccurredAt), f.Seq, rulesArg, f.ErrorGroupKey,
			)
		}
		if _, err := tx.Exec(`
			INSERT INTO friction_findings (
				session_id, kind, detector, message_ordinal, call_index,
				tool_name, label, text, evidence, title, fingerprint,
				occurred_at, seq, rules_version, error_group_key
			) VALUES `+MultiRowPlaceholders(len(batch), columns), args...,
		); err != nil {
			return false, fmt.Errorf("inserting friction finding for %s: %w", sessionID, err)
		}
	}
	return true, nil
}

// SettledFriction is the terminal friction state for a usage-only archive,
// which stores no reviewable text: no rows, current version, so backfill
// does not revisit it.
func SettledFriction() SessionFrictionUpdate {
	return SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion,
		Hash:         FrictionHash(nil, friction.RulesVersion),
	}
}

// Both retention sweeps and replacement imports can strip a tool result.
// Remove cached copies of the output. An error with empty text records
// only the retained failure status and stays valid after stripping.
func removeStrippedToolErrorsTx(tx transactionQueries, sessionID string) error {
	res, err := tx.Exec(`DELETE FROM friction_findings AS f
		WHERE f.session_id = ? AND f.kind = ? AND f.text <> '' AND EXISTS (
			SELECT 1 FROM messages m JOIN tool_calls tc ON tc.message_id = m.id
			WHERE m.session_id = f.session_id AND m.ordinal = f.message_ordinal
			  AND tc.payload_stripped = 1
		)`, sessionID, friction.KindError)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.Exec(`UPDATE sessions SET friction_hash = '',
		friction_count = (SELECT count(*) FROM friction_findings WHERE session_id = ?1)
		WHERE id = ?1`, sessionID)
	return err
}

// clearSessionFrictionTx drops a session's friction and marks it for
// recompute with an empty rules version after copied content is projected.
func clearSessionFrictionTx(tx transactionQueries, sessionID string) error {
	return ReplaceSessionFrictionTx(tx, sessionID, SessionFrictionUpdate{})
}

// FrictionDayBounds returns the first instant of date and the following date.
// A skipped date has an empty interval; a repeated midnight uses its first occurrence.
func FrictionDayBounds(date string, loc *time.Location) (time.Time, time.Time, error) {
	start, end, err := timeutil.DateBounds(date, loc)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parsing friction date %q: %w", date, err)
	}
	return start, end, nil
}

// purgeDeletedSessionsFromFrictionTx removes permanently deleted sessions from
// saved digests, digest membership, and local pattern recurrence rows in the
// caller's delete transaction. Caller must run this after DELETE FROM sessions
// so surviving session lookups exclude the deleted sessions.
func purgeDeletedSessionsFromFrictionTx(
	ctx context.Context, tx *sql.Tx, ids []string,
) error {
	if len(ids) == 0 {
		return nil
	}
	deletedSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			deletedSet[id] = true
		}
	}
	if len(deletedSet) == 0 {
		return nil
	}
	uniqueIDs := slices.Sorted(maps.Keys(deletedSet))

	membersByDate := map[string]int{}
	affectedDates := map[string]bool{}
	affectedFingerprints := map[string]bool{}

	if err := QueryChunked(uniqueIDs, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := tx.QueryContext(ctx, `
			SELECT date, COUNT(*)
			FROM friction_digest_sessions
			WHERE subject_kind = 'session' AND subject_id IN `+ph+`
			GROUP BY date`, args...)
		if err != nil {
			return fmt.Errorf("finding friction digest dates for deleted sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var date string
			var count int
			if err := rows.Scan(&date, &count); err != nil {
				return err
			}
			membersByDate[date] += count
			affectedDates[date] = true
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	if err := QueryChunked(uniqueIDs, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := tx.QueryContext(ctx, `
			SELECT fingerprint, last_seen_date
			FROM friction_patterns
			WHERE last_subject_id IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("finding friction patterns for deleted sessions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var fp, lastDate string
			if err := rows.Scan(&fp, &lastDate); err != nil {
				return err
			}
			affectedFingerprints[fp] = true
			if lastDate != "" {
				affectedDates[lastDate] = true
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	if len(affectedDates) == 0 && len(affectedFingerprints) == 0 {
		return nil
	}

	if len(membersByDate) > 0 {
		if err := QueryChunked(uniqueIDs, func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM friction_digest_sessions
				WHERE subject_kind = 'session' AND subject_id IN `+ph, args...,
			); err != nil {
				return fmt.Errorf("deleting friction digest membership: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Count surviving digest session members per affected date so deleting a
	// previously omitted session does not subtract from live sessions that had
	// no findings.
	survivingMembersByDate := map[string]int{}
	if len(membersByDate) > 0 {
		if err := QueryChunked(slices.Sorted(maps.Keys(membersByDate)), func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			rows, err := tx.QueryContext(ctx, `
				SELECT ds.date, COUNT(*)
				FROM friction_digest_sessions ds
				JOIN sessions s ON s.id = ds.subject_id
				WHERE ds.subject_kind = 'session' AND s.deleted_at IS NULL AND ds.date IN `+ph+`
				GROUP BY ds.date`, args...)
			if err != nil {
				return fmt.Errorf("counting surviving friction digest members: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var date string
				var count int
				if err := rows.Scan(&date, &count); err != nil {
					return err
				}
				survivingMembersByDate[date] = count
			}
			return rows.Err()
		}); err != nil {
			return err
		}
	}

	for _, date := range slices.Sorted(maps.Keys(affectedDates)) {
		var (
			snapshotJSON string
			revision     int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT snapshot_json, revision
			FROM friction_digests
			WHERE date = ?`, date,
		).Scan(&snapshotJSON, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading friction digest %s for purge: %w", date, err)
		}
		if snapshotJSON == "" {
			continue
		}
		snap, err := friction.DecodeStoredSnapshot([]byte(snapshotJSON))
		if err != nil {
			return fmt.Errorf("decoding friction digest %s for purge: %w", date, err)
		}
		removedScanned := 0
		if membersByDate[date] > 0 {
			removedScanned = max(0, snap.SessionsScanned-survivingMembersByDate[date])
		}
		updated, changed, deltas, _ := friction.PurgeSessionsFromSnapshot(
			snap, deletedSet, removedScanned,
		)
		for fp := range deltas {
			affectedFingerprints[fp] = true
		}
		if !changed {
			continue
		}
		newSnapJSON, err := friction.EncodeStoredSnapshot(updated)
		if err != nil {
			return fmt.Errorf("encoding scrubbed friction digest %s: %w", date, err)
		}
		md := friction.RenderMarkdown(updated.DigestSnapshot)
		summary := friction.RenderSummaryJSON(updated.DigestSnapshot)
		sum := sha256.Sum256(md)
		if _, err := tx.ExecContext(ctx, `
			UPDATE friction_digests
			SET sessions_scanned = ?,
			    snapshot_json = ?,
			    summary_json = ?,
			    markdown = ?,
			    markdown_sha256 = ?,
			    revision = ?
			WHERE date = ?`,
			updated.SessionsScanned, string(newSnapJSON), string(summary),
			string(md), hex.EncodeToString(sum[:]), revision+1, date,
		); err != nil {
			return fmt.Errorf("updating scrubbed friction digest %s: %w", date, err)
		}
		// Remove saved model-written friction_review summaries for this date so
		// text synthesized from permanently deleted sessions is purged too.
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM insights
			WHERE type = 'llm_canned' AND kind = 'friction_review'
			  AND date_from = ? AND date_to = ?`, date, date,
		); err != nil {
			return fmt.Errorf("deleting friction review insights for %s: %w", date, err)
		}
	}

	if len(affectedFingerprints) == 0 {
		return nil
	}

	// Recompute affected pattern recurrence strictly from frozen digest
	// snapshots so mutable friction_findings (undigested errors on resumed
	// sessions, or cleared findings after exceeding scan budget) never distort
	// or erase surviving patterns.
	fpList := slices.Sorted(maps.Keys(affectedFingerprints))
	existingPatterns := map[string]bool{}
	var minDate, maxDate string
	if err := QueryChunked(fpList, func(chunk []string) error {
		ph, args := InPlaceholders(chunk)
		rows, err := tx.QueryContext(ctx, `
			SELECT fingerprint, first_seen_date, last_seen_date
			FROM friction_patterns
			WHERE fingerprint IN `+ph, args...)
		if err != nil {
			return fmt.Errorf("reading friction patterns for purge: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var fp, first, last string
			if err := rows.Scan(&fp, &first, &last); err != nil {
				return err
			}
			existingPatterns[fp] = true
			if minDate == "" || (first != "" && first < minDate) {
				minDate = first
			}
			if maxDate == "" || last > maxDate {
				maxDate = last
			}
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	if len(existingPatterns) == 0 {
		return nil
	}

	snapshots := map[string]friction.StoredSnapshot{}
	referencedSessions := map[string]bool{}
	if minDate != "" && maxDate != "" {
		if err := func() error {
			rows, err := tx.QueryContext(ctx, `
				SELECT date, snapshot_json
				FROM friction_digests
				WHERE date >= ? AND date <= ?
				ORDER BY date ASC`, minDate, maxDate)
			if err != nil {
				return fmt.Errorf("loading friction digests for pattern recompute: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var date, raw string
				if err := rows.Scan(&date, &raw); err != nil {
					return err
				}
				if raw == "" || strings.TrimSpace(raw) == "{}" {
					continue
				}
				snap, err := friction.DecodeStoredSnapshot([]byte(raw))
				if err != nil {
					return fmt.Errorf("decoding friction digest %s for recompute: %w", date, err)
				}
				snapshots[date] = snap
				for _, sig := range snap.Signals {
					if sig.SubjectKind != friction.SubjectDiagnostic && existingPatterns[sig.Fingerprint()] && sig.SubjectID != "" {
						referencedSessions[sig.SubjectID] = true
					}
				}
				for _, ps := range snap.Counted {
					if existingPatterns[ps.Fingerprint] && ps.SubjectID != "" {
						referencedSessions[ps.SubjectID] = true
					}
				}
			}
			return rows.Err()
		}(); err != nil {
			return err
		}
	}

	// Keep sessions that still exist in sessions (including trashed ones so
	// restoration from Trash preserves their frozen contribution); permanently
	// deleted sessions are already gone from sessions.
	survivingSessions := map[string]bool{}
	if len(referencedSessions) > 0 {
		if err := QueryChunked(slices.Sorted(maps.Keys(referencedSessions)), func(chunk []string) error {
			ph, args := InPlaceholders(chunk)
			rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id IN `+ph, args...)
			if err != nil {
				return fmt.Errorf("checking surviving friction sessions: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				survivingSessions[id] = true
			}
			return rows.Err()
		}); err != nil {
			return err
		}
	}

	recomputed := friction.RecomputePatternsFromSnapshots(snapshots, existingPatterns, survivingSessions)
	for _, fp := range slices.Sorted(maps.Keys(existingPatterns)) {
		rec, ok := recomputed[fp]
		if !ok || rec.SessionCount == 0 {
			if err := deleteFrictionPatternTx(ctx, tx, fp); err != nil {
				return err
			}
			continue
		}
		var ordArg any
		if rec.LastOrdinal != nil {
			ordArg = *rec.LastOrdinal
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE friction_patterns
			SET occurrence_count = ?,
			    session_count = ?,
			    first_seen_date = ?,
			    last_seen_date = ?,
			    last_subject_id = ?,
			    last_ordinal = ?
			WHERE fingerprint = ?`,
			rec.OccurrenceCount, rec.SessionCount,
			rec.FirstSeenDate, rec.LastSeenDate,
			rec.LastSubjectID, ordArg, fp,
		); err != nil {
			return fmt.Errorf("updating friction pattern %s after purge: %w", fp, err)
		}
	}
	return nil
}

func deleteFrictionPatternTx(ctx context.Context, tx *sql.Tx, fingerprint string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM friction_patterns WHERE fingerprint = ?`, fingerprint,
	); err != nil {
		return fmt.Errorf("deleting friction pattern %s: %w", fingerprint, err)
	}
	// Preserve explicit user pause preferences ("paused" carries no session text)
	// while removing retry / needs_person error state.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM friction_filing_state WHERE fingerprint = ? AND state <> 'paused'`, fingerprint,
	); err != nil {
		return fmt.Errorf("deleting friction filing state %s: %w", fingerprint, err)
	}
	return nil
}
