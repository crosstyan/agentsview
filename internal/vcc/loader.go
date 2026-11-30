package vcc

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

// LoadFromDB loads a session and all of its messages atomically from a local
// SQLite archive using a read-only MessageSnapshot (preserving lossless
// DialogueText, ThinkingText, ToolCalls, ResultEvents, and IsCompactBoundary)
// and compiles them into a VCC Document.
func LoadFromDB(
	ctx context.Context,
	database *db.DB,
	sessionID string,
	opts CompileOptions,
) (*Document, error) {
	if database == nil {
		return nil, errors.New("vcc: nil database")
	}
	session, err := database.GetSession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("loading session %s: %w", sessionID, err)
	}
	if session == nil {
		return nil, fmt.Errorf("%w: %s", service.ErrSessionNotFound, sessionID)
	}

	snap, err := database.BeginMessageSnapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("opening message snapshot: %w", err)
	}
	defer snap.Close()

	var all []db.Message
	from := 0
	for {
		page, err := snap.GetMessages(ctx, sessionID, from, db.MaxMessageLimit, true)
		if err != nil {
			return nil, fmt.Errorf("reading messages for %s: %w", sessionID, err)
		}
		if len(page) == 0 {
			break
		}
		all = append(all, page...)
		if len(page) < db.MaxMessageLimit {
			break
		}
		next := page[len(page)-1].Ordinal + 1
		if next <= from {
			break
		}
		from = next
	}

	revision := ""
	if session.TranscriptRevision != nil {
		revision = *session.TranscriptRevision
	}
	return Compile(*session, all, revision, opts), nil
}

// LoadFromService loads a session and all of its messages through the
// transport-neutral SessionService (used as a fallback when no local SQLite DB
// is available, such as explicit --server or --pg reads) and compiles them
// into a VCC Document.
func LoadFromService(
	ctx context.Context,
	svc service.SessionService,
	sessionID string,
	opts CompileOptions,
) (*Document, error) {
	if svc == nil {
		return nil, errors.New("vcc: nil session service")
	}
	detail, err := svc.Get(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("loading session %s: %w", sessionID, err)
	}
	if detail == nil {
		return nil, fmt.Errorf("%w: %s", service.ErrSessionNotFound, sessionID)
	}

	var all []db.Message
	from := 0
	revision := ""
	if detail.TranscriptRevision != nil {
		revision = *detail.TranscriptRevision
	}

	for {
		fromCopy := from
		page, err := svc.Messages(ctx, detail.ID, service.MessageFilter{
			From:             &fromCopy,
			Direction:        "asc",
			Limit:            db.MaxMessageLimit,
			ExpectedRevision: revision,
		})
		if err != nil {
			return nil, fmt.Errorf("reading messages for %s: %w", detail.ID, err)
		}
		if revision == "" && page.TranscriptRevision != "" {
			revision = page.TranscriptRevision
		}
		if len(page.Messages) == 0 {
			break
		}
		all = append(all, page.Messages...)
		if len(page.Messages) < db.MaxMessageLimit {
			break
		}
		next := page.Messages[len(page.Messages)-1].Ordinal + 1
		if next <= from {
			break
		}
		from = next
	}
	return Compile(detail.Session, all, revision, opts), nil
}
