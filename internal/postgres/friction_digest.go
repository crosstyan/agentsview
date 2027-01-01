package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
)

// FrictionAvailable reports whether startup proved this role can write the
// friction review tables. pg serve runs the friction-review job only then.
func (s *Store) FrictionAvailable() bool { return s.runtimeState().frictionAvailable.Load() }

// FrictionDiagnosticsAvailable reports whether startup proved this role can
// read diagnostic events. Session review remains available without this grant.
func (s *Store) FrictionDiagnosticsAvailable() bool {
	return s.runtimeState().frictionDiagnosticsAvailable.Load()
}

func (s *Store) probeFrictionDiagnosticRead(ctx context.Context) (available bool) {
	rows, err := s.pg.QueryContext(ctx, "SELECT id FROM diagnostic_events LIMIT 0")
	if err != nil {
		if isInsufficientPrivilege(err) {
			log.Printf(
				"friction diagnostics unavailable: GRANT SELECT ON diagnostic_events TO <serve role>: %v",
				err,
			)
		} else if !isUndefinedTable(err) {
			log.Printf("friction diagnostics read probe: %v", err)
		}
		return false
	}
	defer func() {
		if err := rows.Close(); err != nil {
			log.Printf("friction diagnostics read probe: %v", err)
			available = false
		}
	}()
	if err := rows.Err(); err != nil {
		log.Printf("friction diagnostics read probe: %v", err)
		return false
	}
	return true
}

// sessionVersionColumnPG selects the engine's committed row version.
// Both values change with session updates without relying on writer versions.
func sessionVersionColumnPG(ctx context.Context, pg hostedQuerier) (string, error) {
	var version string
	if err := pg.QueryRowContext(ctx, "SELECT version()").Scan(&version); err != nil {
		return "", fmt.Errorf("reading database engine: %w", err)
	}
	if strings.HasPrefix(version, "CockroachDB") {
		return "crdb_internal_mvcc_timestamp", nil
	}
	return "xmin", nil
}

// DetectFrictionAvailability probes review writes and diagnostic reads
// separately. A missing review table or a read-only role disables the job;
// missing diagnostic access only disables diagnostic signals, so startup
// never fails on this optional feature (spec §20).
func (s *Store) DetectFrictionAvailability(ctx context.Context) {
	s.runtimeState().frictionDiagnosticsAvailable.Store(s.probeFrictionDiagnosticRead(ctx))
	s.runtimeState().frictionIssueLinksWritable.Store(s.probeFrictionIssueLinkWrite(ctx))
	for _, table := range []string{"friction_digests", "friction_digest_sessions", "friction_patterns"} {
		if !pgHasTable(ctx, s.pg, table) {
			s.runtimeState().frictionAvailable.Store(false)
			return
		}
	}
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err == nil {
		_, err = s.pg.ExecContext(ctx, "SELECT "+column+" FROM sessions LIMIT 0")
	}
	if err != nil {
		log.Printf("friction: session version probe: %v", err)
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		log.Printf("friction: capability probe: %v", err)
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO friction_digests (date, timezone, rules_version, built_at,
			sessions_scanned, snapshot_json, summary_json, markdown,
			markdown_sha256, run_id)
		VALUES ('0000-00-00', 'UTC', '', NOW(), 0, '', '', '', '', '')
		ON CONFLICT (date) DO NOTHING`)
	if err == nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO friction_digest_sessions (subject_id, date, subject_kind)
			VALUES ('friction-capability-probe', '0000-00-00', 'diagnostic')
			ON CONFLICT (subject_id) DO NOTHING`)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO friction_patterns (fingerprint, kind, title,
				first_seen_date, last_seen_date, occurrence_count, session_count,
				last_subject_id)
			VALUES ('friction-capability-probe', 'pattern', '',
				'0000-00-00', '0000-00-00', 0, 0, 'friction-capability-probe')
			ON CONFLICT (fingerprint) DO NOTHING`)
	}
	if err == nil {
		for _, query := range []string{
			"UPDATE friction_digests SET revision = revision WHERE date = '0000-00-00'",
			"UPDATE friction_patterns SET title = title WHERE fingerprint = 'friction-capability-probe'",
		} {
			if _, err = tx.ExecContext(ctx, query); err != nil {
				break
			}
		}
	}
	if err != nil {
		if !IsReadOnlyError(err) {
			log.Printf("friction: capability probe: %v", err)
		}
		s.runtimeState().frictionAvailable.Store(false)
		return
	}
	s.runtimeState().frictionAvailable.Store(true)
}

func (s *Store) FrictionPendingDates(ctx context.Context, first, last string, loc *time.Location) ([]string, error) {
	from, _, err := db.FrictionDayBounds(first, loc)
	if err != nil {
		return nil, err
	}
	_, to, err := db.FrictionDayBounds(last, loc)
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.QueryContext(ctx, `
  SELECT COALESCE(s.ended_at, s.started_at)
  FROM sessions s
  LEFT JOIN friction_digest_sessions ds ON ds.subject_id = s.id
  WHERE s.deleted_at IS NULL AND ds.subject_id IS NULL
   AND s.friction_rules_version <> ''
   AND s.friction_rules_version NOT LIKE '%:skipped'
   AND COALESCE(s.ended_at, s.started_at) >= $1
   AND COALESCE(s.ended_at, s.started_at) < $2`, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("listing pending friction dates: %w", err)
	}
	defer rows.Close()
	dates := map[string]bool{}
	for rows.Next() {
		var ts time.Time
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		dates[ts.In(loc).Format("2006-01-02")] = true
	}
	return slices.Sorted(maps.Keys(dates)), rows.Err()
}

const frictionSubjectsSQL = `
 WITH candidates AS (
  SELECT s.id
  FROM sessions s
  WHERE s.deleted_at IS NULL
   AND COALESCE(s.ended_at, s.started_at) >= $1
   AND COALESCE(s.ended_at, s.started_at) < $2
   AND NOT EXISTS (SELECT 1 FROM friction_digest_sessions ds WHERE ds.subject_id = s.id)
  UNION ALL
  SELECT subject_id FROM friction_digest_sessions WHERE $3 AND date = $4
 )
 SELECT s.id, s.machine, COALESCE(s.file_path, ''), s.agent,
  (s.parent_session_id IS NOT NULL AND s.relationship_type = 'subagent'),
  COALESCE(s.ended_at, s.started_at), s.friction_rules_version,
  s.%s::text
 FROM candidates c JOIN sessions s ON s.id = c.id
 WHERE s.deleted_at IS NULL`

func (s *Store) FrictionSubjectsForDate(
	ctx context.Context, date string, loc *time.Location, includeDigested bool,
) ([]frictiondb.FrictionSubject, error) {
	from, to, err := db.FrictionDayBounds(date, loc)
	if err != nil {
		return nil, err
	}
	labels, err := s.GetMachineLabels(ctx)
	if err != nil {
		return nil, err
	}
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return nil, err
	}
	rows, err := s.pg.QueryContext(ctx, fmt.Sprintf(frictionSubjectsSQL, column),
		from.UTC(), to.UTC(), includeDigested, date)
	if err != nil {
		return nil, fmt.Errorf("listing friction subjects: %w", err)
	}
	defer rows.Close()
	out := []frictiondb.FrictionSubject{}
	for rows.Next() {
		var (
			sub     frictiondb.FrictionSubject
			machine string
			last    sql.NullTime
		)
		if err := rows.Scan(&sub.SubjectID, &machine, &sub.FilePath, &sub.Agent,
			&sub.IsSubAgent, &last, &sub.RulesVersion, &sub.SessionVersion); err != nil {
			return nil, fmt.Errorf("scanning friction subject: %w", err)
		}
		if last.Valid {
			sub.LastActivity = last.Time.UTC()
		}
		sub.SubjectKind = friction.SubjectSession
		sub.Machine = machine
		if label := labels[machine]; label != "" {
			sub.Machine = label
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func (s *Store) FrictionFindingsForSubjects(
	ctx context.Context, subjectIDs []string,
) ([]db.FrictionFinding, error) {
	out := []db.FrictionFinding{}
	for start := 0; start < len(subjectIDs); start += 500 {
		chunk := subjectIDs[start:min(start+500, len(subjectIDs))]
		findings, err := s.frictionFindingsChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		out = append(out, findings...)
	}
	// PG has no rowid tiebreak; seq is unique within a session's findings.
	// Sort in Go with byte order so collation never differs from SQLite.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

func (s *Store) frictionFindingsChunk(
	ctx context.Context, subjectIDs []string,
) ([]db.FrictionFinding, error) {
	pb := &paramBuilder{}
	in := pgInPlaceholders(subjectIDs, pb)
	rows, err := s.pg.QueryContext(ctx, `
		SELECT session_id, kind, detector, message_ordinal, call_index,
			tool_name, label, text, evidence, title, fingerprint,
			occurred_at, seq, rules_version
		FROM friction_findings
		WHERE session_id IN `+in, pb.args...)
	if err != nil {
		return nil, fmt.Errorf("loading friction findings: %w", err)
	}
	defer rows.Close()
	out := []db.FrictionFinding{}
	for rows.Next() {
		var (
			f         db.FrictionFinding
			ord, call sql.NullInt64
			occurred  sql.NullTime
		)
		if err := rows.Scan(&f.SessionID, &f.Kind, &f.Detector, &ord, &call,
			&f.ToolName, &f.Label, &f.Text, &f.Evidence, &f.Title, &f.Fingerprint,
			&occurred, &f.Seq, &f.RulesVersion); err != nil {
			return nil, fmt.Errorf("scanning friction finding: %w", err)
		}
		if ord.Valid {
			f.MessageOrdinal = new(int(ord.Int64))
		}
		if call.Valid {
			f.CallIndex = new(int(call.Int64))
		}
		if occurred.Valid {
			f.OccurredAt = new(occurred.Time.UTC())
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) SaveFrictionDigest(
	ctx context.Context, d frictiondb.FrictionDigest,
	subjects []frictiondb.FrictionDigestSubject, patterns []frictiondb.FrictionPatternUpdate,
) error {
	column, err := sessionVersionColumnPG(ctx, s.pg)
	if err != nil {
		return err
	}
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning friction digest tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var res sql.Result
	// Push updates each session in the same transaction as its findings and
	// usage. When the role has UPDATE privilege on sessions, lock each row
	// FOR SHARE in ID order so concurrent trash or permanent deletion
	// serializes with saving this digest. Restricted serve roles that hold
	// only SELECT on sessions fall back to an unlocked version read; outward
	// digest, pattern, and filing reads still filter non-live sessions.
	var canLockSessions bool
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(has_table_privilege(to_regclass('sessions'), 'UPDATE'), false)`,
	).Scan(&canLockSessions); err != nil {
		return fmt.Errorf("checking session lock privilege: %w", err)
	}
	versionQuery := `SELECT ` + column + `::text FROM sessions WHERE id = $1 AND deleted_at IS NULL`
	if canLockSessions {
		versionQuery += ` FOR SHARE`
	}
	orderedSubjects := slices.Clone(subjects)
	sort.Slice(orderedSubjects, func(i, j int) bool {
		return orderedSubjects[i].SubjectID < orderedSubjects[j].SubjectID
	})
	for _, sub := range orderedSubjects {
		if sub.SessionVersion == "" {
			continue
		}
		var version string
		err := tx.QueryRowContext(ctx, versionQuery, sub.SubjectID).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return frictiondb.ErrFrictionSubjectsChanged
		}
		if err != nil {
			return fmt.Errorf("checking friction session version: %w", err)
		}
		if version != sub.SessionVersion {
			return frictiondb.ErrFrictionSubjectsChanged
		}
	}
	if d.Revision <= 1 {
		res, err = tx.ExecContext(ctx, `
			INSERT INTO friction_digests (date, timezone, rules_version, built_at,
				revision, sessions_scanned, snapshot_json, summary_json, markdown,
				markdown_sha256, run_id)
			VALUES ($1, $2, $3, $4, 1, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (date) DO NOTHING`,
			d.Date, d.Timezone, d.RulesVersion, d.BuiltAt.UTC(), d.SessionsScanned,
			string(d.SnapshotJSON), string(d.SummaryJSON), string(d.Markdown),
			d.MarkdownSHA256, d.RunID)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE friction_digests SET timezone = $1, rules_version = $2,
				built_at = $3, revision = $4, sessions_scanned = $5,
				snapshot_json = $6, summary_json = $7, markdown = $8,
				markdown_sha256 = $9, run_id = $10
			WHERE date = $11 AND revision = $12`,
			d.Timezone, d.RulesVersion, d.BuiltAt.UTC(), d.Revision, d.SessionsScanned,
			string(d.SnapshotJSON), string(d.SummaryJSON), string(d.Markdown),
			d.MarkdownSHA256, d.RunID, d.Date, d.Revision-1)
	}
	if err != nil {
		return fmt.Errorf("writing friction digest %s: %w", d.Date, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("writing friction digest %s: %w", d.Date, err)
	} else if n == 0 {
		return frictiondb.ErrFrictionDigestConflict
	}
	for _, sub := range subjects {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO friction_digest_sessions (subject_id, date, subject_kind)
			VALUES ($1, $2, $3) ON CONFLICT (subject_id) DO NOTHING`,
			sub.SubjectID, sub.Date, sub.SubjectKind)
		if err != nil {
			return fmt.Errorf("recording friction subject %s: %w", sub.SubjectID, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("recording friction subject %s: %w", sub.SubjectID, err)
		} else if n == 0 {
			var date string
			if err := tx.QueryRowContext(ctx, `SELECT date FROM friction_digest_sessions WHERE subject_id = $1`, sub.SubjectID).Scan(&date); err != nil {
				return fmt.Errorf("checking friction membership: %w", err)
			}
			if date != d.Date {
				return frictiondb.ErrFrictionMembershipConflict
			}
		}
	}
	for _, p := range patterns {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO friction_patterns (fingerprint, kind, title,
				first_seen_date, last_seen_date, occurrence_count, session_count,
				last_subject_id, last_ordinal)
			VALUES ($1, $2, $3, $4, $4, $5, 1, $6, $7)
			ON CONFLICT (fingerprint) DO UPDATE SET
				kind = EXCLUDED.kind,
				title = EXCLUDED.title,
				occurrence_count = friction_patterns.occurrence_count + EXCLUDED.occurrence_count,
				session_count = friction_patterns.session_count + LEAST(EXCLUDED.occurrence_count, 1),
				first_seen_date = LEAST(friction_patterns.first_seen_date, EXCLUDED.first_seen_date),
				last_subject_id = CASE WHEN EXCLUDED.last_seen_date >= friction_patterns.last_seen_date
					THEN EXCLUDED.last_subject_id ELSE friction_patterns.last_subject_id END,
				last_ordinal = CASE WHEN EXCLUDED.last_seen_date >= friction_patterns.last_seen_date
					THEN EXCLUDED.last_ordinal ELSE friction_patterns.last_ordinal END,
				last_seen_date = GREATEST(friction_patterns.last_seen_date, EXCLUDED.last_seen_date)`,
			p.Fingerprint, p.Kind, p.Title, p.Date, p.Occurrences, p.SubjectID, p.Ordinal); err != nil {
			return fmt.Errorf("updating friction pattern %s: %w", p.Fingerprint, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing friction digest %s: %w", d.Date, err)
	}
	return nil
}

func (s *Store) GetFrictionDigest(ctx context.Context, date string) (*frictiondb.FrictionDigest, error) {
	var (
		d                     frictiondb.FrictionDigest
		snapshot, summary, md string
	)
	err := s.pg.QueryRowContext(ctx, `
		SELECT date, timezone, rules_version, built_at, revision,
			sessions_scanned, snapshot_json, summary_json, markdown,
			markdown_sha256, run_id
		FROM friction_digests WHERE date = $1`, date,
	).Scan(&d.Date, &d.Timezone, &d.RulesVersion, &d.BuiltAt, &d.Revision,
		&d.SessionsScanned, &snapshot, &summary, &md, &d.MarkdownSHA256, &d.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading friction digest %s: %w", date, err)
	}
	d.BuiltAt = d.BuiltAt.UTC()
	d.SnapshotJSON, d.SummaryJSON, d.Markdown = []byte(snapshot), []byte(summary), []byte(md)
	return &d, nil
}

func (s *Store) LatestFrictionDigestDate(ctx context.Context) (string, error) {
	var date string
	if err := s.pg.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(date), '') FROM friction_digests`,
	).Scan(&date); err != nil {
		return "", fmt.Errorf("reading latest friction digest date: %w", err)
	}
	return date, nil
}

func (s *Store) EarliestSessionDate(ctx context.Context, loc *time.Location) (string, error) {
	var earliest sql.NullTime
	if err := s.pg.QueryRowContext(ctx, `
		SELECT MIN(COALESCE(ended_at, started_at)) FROM sessions
		WHERE deleted_at IS NULL`,
	).Scan(&earliest); err != nil {
		return "", fmt.Errorf("reading earliest session date: %w", err)
	}
	if !earliest.Valid {
		return "", nil
	}
	return earliest.Time.In(loc).Format("2006-01-02"), nil
}

func (s *Store) UpdateFrictionDigestRender(
	ctx context.Context, date string, markdown, summaryJSON []byte, revision int,
) error {
	sum := sha256.Sum256(markdown)
	res, err := s.pg.ExecContext(ctx, `
		UPDATE friction_digests
		SET markdown = $1, summary_json = $2, markdown_sha256 = $3, revision = $4
		WHERE date = $5 AND revision = $6`,
		string(markdown), string(summaryJSON), hex.EncodeToString(sum[:]),
		revision, date, revision-1)
	if err != nil {
		return fmt.Errorf("re-rendering friction digest %s: %w", date, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("re-rendering friction digest %s: %w", date, err)
	} else if n == 0 {
		return frictiondb.ErrFrictionDigestConflict
	}
	return nil
}

// FrictionDigestDates lists stored dates without loading their snapshots.
func (s *Store) FrictionDigestDates(ctx context.Context, first, last string) ([]string, error) {
	rows, err := s.pg.QueryContext(ctx, `SELECT date FROM friction_digests WHERE date >= $1 AND date <= $2 ORDER BY date`, first, last)
	if err != nil {
		return nil, fmt.Errorf("listing friction digest dates: %w", err)
	}
	defer rows.Close()
	var dates []string
	for rows.Next() {
		var date string
		if err := rows.Scan(&date); err != nil {
			return nil, err
		}
		dates = append(dates, date)
	}
	return dates, rows.Err()
}

// purgePGDeletedSessionsFromFrictionTx mirrors SQLite's
// purgeDeletedSessionsFromFrictionTx. Schemas without friction review tables
// skip cleanly; when those tables exist, missing write privileges fail the
// delete transaction rather than committing un-scrubbed deleted session text.
func purgePGDeletedSessionsFromFrictionTx(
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
	var (
		hasTables bool
		canPurge  bool
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT
			to_regclass('friction_digests') IS NOT NULL
			AND to_regclass('friction_digest_sessions') IS NOT NULL
			AND to_regclass('friction_patterns') IS NOT NULL,
			COALESCE(
				has_table_privilege(to_regclass('friction_digests'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_digests'), 'UPDATE')
				AND has_table_privilege(to_regclass('friction_digest_sessions'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_digest_sessions'), 'DELETE')
				AND has_table_privilege(to_regclass('friction_patterns'), 'SELECT')
				AND has_table_privilege(to_regclass('friction_patterns'), 'UPDATE')
				AND has_table_privilege(to_regclass('friction_patterns'), 'DELETE'),
				false)`,
	).Scan(&hasTables, &canPurge); err != nil {
		return fmt.Errorf("checking friction purge privileges: %w", err)
	}
	if !hasTables {
		return nil
	}
	if !canPurge {
		return errors.New("purging deleted sessions from friction tables: role lacks required privileges on friction_digests, friction_digest_sessions, or friction_patterns")
	}

	uniqueIDs := slices.Sorted(maps.Keys(deletedSet))
	membersByDate := map[string]int{}
	affectedDates := map[string]bool{}
	affectedFingerprints := map[string]bool{}

	if err := func() error {
		rows, err := tx.QueryContext(ctx, `
			SELECT date, COUNT(*)
			FROM friction_digest_sessions
			WHERE subject_kind = 'session' AND subject_id = ANY($1)
			GROUP BY date`, uniqueIDs)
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
	}(); err != nil {
		return err
	}

	if err := func() error {
		pRows, err := tx.QueryContext(ctx, `
			SELECT fingerprint, last_seen_date
			FROM friction_patterns
			WHERE last_subject_id = ANY($1)`, uniqueIDs)
		if err != nil {
			return fmt.Errorf("finding friction patterns for deleted sessions: %w", err)
		}
		defer pRows.Close()
		for pRows.Next() {
			var fp, lastDate string
			if err := pRows.Scan(&fp, &lastDate); err != nil {
				return err
			}
			affectedFingerprints[fp] = true
			if lastDate != "" {
				affectedDates[lastDate] = true
			}
		}
		return pRows.Err()
	}(); err != nil {
		return err
	}

	if len(affectedDates) == 0 && len(affectedFingerprints) == 0 {
		return nil
	}

	var (
		canDeleteFilingState bool
		canDeleteInsights    bool
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(has_table_privilege(to_regclass('friction_filing_state'), 'DELETE'), false),
			COALESCE(has_table_privilege(to_regclass('insights'), 'DELETE'), false)`,
	).Scan(&canDeleteFilingState, &canDeleteInsights); err != nil {
		return fmt.Errorf("checking friction auxiliary purge privileges: %w", err)
	}

	if len(membersByDate) > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM friction_digest_sessions
			WHERE subject_kind = 'session' AND subject_id = ANY($1)`, uniqueIDs,
		); err != nil {
			return fmt.Errorf("deleting friction digest membership: %w", err)
		}
	}

	survivingMembersByDate := map[string]int{}
	if len(membersByDate) > 0 {
		if err := func() error {
			rows, err := tx.QueryContext(ctx, `
				SELECT ds.date, COUNT(*)::int
				FROM friction_digest_sessions ds
				JOIN sessions s ON s.id = ds.subject_id
				WHERE ds.subject_kind = 'session' AND s.deleted_at IS NULL AND ds.date = ANY($1)
				GROUP BY ds.date`, slices.Sorted(maps.Keys(membersByDate)))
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
		}(); err != nil {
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
			WHERE date = $1
			FOR UPDATE`, date,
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
			SET sessions_scanned = $1,
			    snapshot_json = $2,
			    summary_json = $3,
			    markdown = $4,
			    markdown_sha256 = $5,
			    revision = $6
			WHERE date = $7`,
			updated.SessionsScanned, string(newSnapJSON), string(summary),
			string(md), hex.EncodeToString(sum[:]), revision+1, date,
		); err != nil {
			return fmt.Errorf("updating scrubbed friction digest %s: %w", date, err)
		}
		if canDeleteInsights {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM insights
				WHERE type = 'llm_canned' AND kind = 'friction_review'
				  AND date_from = $1 AND date_to = $1`, date,
			); err != nil {
				return fmt.Errorf("deleting friction review insights for %s: %w", date, err)
			}
		}
	}

	if len(affectedFingerprints) == 0 {
		return nil
	}

	deletePattern := func(fp string) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM friction_patterns WHERE fingerprint = $1`, fp); err != nil {
			return fmt.Errorf("deleting friction pattern %s: %w", fp, err)
		}
		if canDeleteFilingState {
			if _, err := tx.ExecContext(ctx, `DELETE FROM friction_filing_state WHERE fingerprint = $1 AND state <> 'paused'`, fp); err != nil {
				return fmt.Errorf("deleting friction filing state %s: %w", fp, err)
			}
		}
		return nil
	}

	fpList := slices.Sorted(maps.Keys(affectedFingerprints))
	existingPatterns := map[string]bool{}
	var minDate, maxDate string
	if err := func() error {
		rows, err := tx.QueryContext(ctx, `
			SELECT fingerprint, first_seen_date, last_seen_date
			FROM friction_patterns
			WHERE fingerprint = ANY($1)
			ORDER BY fingerprint
			FOR UPDATE`, fpList)
		if err != nil {
			return fmt.Errorf("locking friction patterns for purge: %w", err)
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
	}(); err != nil {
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
				WHERE date >= $1 AND date <= $2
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

	survivingSessions := map[string]bool{}
	if len(referencedSessions) > 0 {
		if err := func() error {
			rows, err := tx.QueryContext(ctx, `
				SELECT id FROM sessions WHERE id = ANY($1)`,
				slices.Sorted(maps.Keys(referencedSessions)))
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
		}(); err != nil {
			return err
		}
	}

	recomputed := friction.RecomputePatternsFromSnapshots(snapshots, existingPatterns, survivingSessions)
	for _, fp := range slices.Sorted(maps.Keys(existingPatterns)) {
		rec, ok := recomputed[fp]
		if !ok || rec.SessionCount == 0 {
			if err := deletePattern(fp); err != nil {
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
			SET occurrence_count = $1,
			    session_count = $2,
			    first_seen_date = $3,
			    last_seen_date = $4,
			    last_subject_id = $5,
			    last_ordinal = $6
			WHERE fingerprint = $7`,
			rec.OccurrenceCount, rec.SessionCount,
			rec.FirstSeenDate, rec.LastSeenDate,
			rec.LastSubjectID, ordArg, fp,
		); err != nil {
			return fmt.Errorf("updating friction pattern %s after purge: %w", fp, err)
		}
	}
	return nil
}
