// ABOUTME: Read-only MCP tools exposing View-oriented Conversation Compiler
// ABOUTME: (VCC) brief/full views, canonical line reads, and hybrid-adaptive search.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/vcc"
)

const (
	defaultVCCSearchSessions = 5
	maxVCCSearchSessions     = 15
)

func vccContentBudget(ctx context.Context) int {
	return max(responseBudget(ctx)-1500, 512)
}

func (t *toolset) loadVCCDocument(
	ctx context.Context,
	sessionID string,
	includeSidechain bool,
) (*vcc.Document, error) {
	detail, err := t.resolveSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	opts := vcc.CompileOptions{
		RevealSecrets:    false,
		IncludeSidechain: includeSidechain,
	}
	if t.openLocalDB != nil {
		if database, dbErr := t.openLocalDB(ctx); dbErr == nil {
			defer database.Close()
			if doc, loadErr := vcc.LoadFromDB(ctx, database, detail.ID, opts); loadErr == nil {
				return doc, nil
			}
		}
	}
	return vcc.LoadFromService(ctx, t.svc, detail.ID, opts)
}

// --- get_vcc_view ---

type getVCCViewIn struct {
	SessionID        string `json:"session_id" jsonschema:"Full stored session ID or unique raw UUID."`
	View             string `json:"view,omitempty" jsonschema:"brief (default) or full."`
	Chunk            int    `json:"chunk,omitempty" jsonschema:"1-based compaction chunk index; omit or 0 for latest (newest) chunk."`
	StartLine        int    `json:"start_line,omitempty" jsonschema:"1-based rendered line offset to continue a truncated response."`
	MaxBlockLines    int    `json:"max_block_lines,omitempty" jsonschema:"Max lines per prose block in brief view (default 40)."`
	IncludeSidechain bool   `json:"include_sidechain,omitempty" jsonschema:"Include sidechain messages (default false)."`
}

type getVCCViewOut struct {
	SessionID          string `json:"session_id"`
	Agent              string `json:"agent"`
	Project            string `json:"project,omitempty"`
	View               string `json:"view"`
	Chunk              int    `json:"chunk"`
	TotalChunks        int    `json:"total_chunks"`
	TotalLines         int    `json:"total_lines"`
	TranscriptRevision string `json:"transcript_revision,omitempty"`
	Content            string `json:"content"`
	Truncated          bool   `json:"truncated,omitempty"`
	NextStartLine      int    `json:"next_start_line,omitempty"`
}

func (t *toolset) getVCCView(
	ctx context.Context, _ *mcp.CallToolRequest, in getVCCViewIn,
) (*mcp.CallToolResult, getVCCViewOut, error) {
	view := strings.ToLower(strings.TrimSpace(in.View))
	if view == "" {
		view = "brief"
	}
	if view != "brief" && view != "full" {
		return nil, getVCCViewOut{}, fmt.Errorf("invalid view %q: want brief or full", in.View)
	}
	doc, err := t.loadVCCDocument(ctx, in.SessionID, in.IncludeSidechain)
	if err != nil {
		return nil, getVCCViewOut{}, err
	}
	chunk, err := doc.ChunkByNumber(in.Chunk)
	if err != nil {
		return nil, getVCCViewOut{}, err
	}

	var rendered string
	if view == "full" {
		rendered = vcc.RenderFull(chunk, true)
	} else {
		rendered = vcc.RenderBrief(doc, chunk, vcc.BriefOptions{MaxBlockLines: in.MaxBlockLines})
	}

	content, truncated, nextLine := vcc.SliceLines(rendered, in.StartLine, vccContentBudget(ctx))
	out := getVCCViewOut{
		SessionID:          doc.Session.ID,
		Agent:              doc.Session.Agent,
		Project:            doc.Session.Project,
		View:               view,
		Chunk:              chunk.Index,
		TotalChunks:        chunk.TotalChunks,
		TotalLines:         chunk.TotalLines(),
		TranscriptRevision: doc.TranscriptRevision,
		Content:            content,
		Truncated:          truncated,
		NextStartLine:      nextLine,
	}
	return nil, out, nil
}

// --- read_vcc_lines ---

type readVCCLinesIn struct {
	SessionID        string `json:"session_id" jsonschema:"Full stored session ID or unique raw UUID."`
	Ranges           string `json:"ranges" jsonschema:"Canonical 1-based line ranges such as '18-20,23-40' or 'L18-20'."`
	Chunk            int    `json:"chunk,omitempty" jsonschema:"1-based compaction chunk index; omit or 0 for latest chunk."`
	Context          int    `json:"context,omitempty" jsonschema:"Extra surrounding lines on each side (default 0, max 50)."`
	StartLine        int    `json:"start_line,omitempty" jsonschema:"1-based output line offset to continue a truncated response."`
	ExpectedRevision string `json:"expected_revision,omitempty" jsonschema:"Optional transcript_revision from get_vcc_view or search_vcc_adaptive to verify coordinates are still current."`
	IncludeSidechain bool   `json:"include_sidechain,omitempty"`
}

type readVCCLinesOut struct {
	SessionID          string          `json:"session_id"`
	Chunk              int             `json:"chunk"`
	TotalChunks        int             `json:"total_chunks"`
	TotalLines         int             `json:"total_lines"`
	TranscriptRevision string          `json:"transcript_revision,omitempty"`
	Ranges             []vcc.LineRange `json:"ranges"`
	Content            string          `json:"content"`
	Truncated          bool            `json:"truncated,omitempty"`
	NextStartLine      int             `json:"next_start_line,omitempty"`
}

func (t *toolset) readVCCLines(
	ctx context.Context, _ *mcp.CallToolRequest, in readVCCLinesIn,
) (*mcp.CallToolResult, readVCCLinesOut, error) {
	ranges, err := vcc.ParseLineRanges(in.Ranges)
	if err != nil {
		return nil, readVCCLinesOut{}, err
	}
	ctxLines := in.Context
	if ctxLines < 0 {
		ctxLines = 0
	}
	if ctxLines > 50 {
		ctxLines = 50
	}
	doc, err := t.loadVCCDocument(ctx, in.SessionID, in.IncludeSidechain)
	if err != nil {
		return nil, readVCCLinesOut{}, err
	}
	if in.ExpectedRevision != "" && doc.TranscriptRevision != "" && doc.TranscriptRevision != in.ExpectedRevision {
		return nil, readVCCLinesOut{}, fmt.Errorf("%w: transcript revision changed (%s -> %s); re-run get_vcc_view",
			service.ErrSourceChanged, in.ExpectedRevision, doc.TranscriptRevision)
	}
	chunk, err := doc.ChunkByNumber(in.Chunk)
	if err != nil {
		return nil, readVCCLinesOut{}, err
	}
	readRes, err := vcc.ReadRanges(chunk, ranges, ctxLines)
	if err != nil {
		return nil, readVCCLinesOut{}, err
	}
	content, truncated, nextLine := vcc.SliceLines(readRes.Content, in.StartLine, vccContentBudget(ctx))
	out := readVCCLinesOut{
		SessionID:          doc.Session.ID,
		Chunk:              readRes.Chunk,
		TotalChunks:        readRes.TotalChunks,
		TotalLines:         readRes.TotalLines,
		TranscriptRevision: doc.TranscriptRevision,
		Ranges:             readRes.Ranges,
		Content:            content,
		Truncated:          truncated,
		NextStartLine:      nextLine,
	}
	return nil, out, nil
}

// --- search_vcc_adaptive ---

type searchVCCAdaptiveIn struct {
	Query            string   `json:"query" jsonschema:"Concept query, keywords, or RE2 regex (when mode='regex')."`
	SessionID        string   `json:"session_id,omitempty" jsonschema:"Restrict adaptive projection to one session ID or raw UUID."`
	Mode             string   `json:"mode,omitempty" jsonschema:"hybrid (default for messages), semantic, fts, substring, or regex."`
	Modality         string   `json:"modality,omitempty" jsonschema:"index (default for cross-session) or document (default for single-session)."`
	Sources          []string `json:"sources,omitempty" jsonschema:"Optional source filter: messages, thinking, tool_input, tool_result."`
	Scope            string   `json:"scope,omitempty" jsonschema:"top, all (default), or subordinate."`
	Project          string   `json:"project,omitempty"`
	Agent            string   `json:"agent,omitempty"`
	Limit            int      `json:"limit,omitempty" jsonschema:"Max sessions to project (default 5, max 15)."`
	IncludeActive    bool     `json:"include_active,omitempty" jsonschema:"Include sessions active in the last 10 minutes (default false unless session_id is set)."`
	IncludeOneShot   bool     `json:"include_one_shot,omitempty"`
	IncludeAutomated bool     `json:"include_automated,omitempty"`
	CurrentSessionID string   `json:"current_session_id,omitempty" jsonschema:"Exclude this active session ID instead of the 10-minute heuristic."`
}

type vccAdaptiveSessionHit struct {
	SessionID          string              `json:"session_id"`
	Agent              string              `json:"agent"`
	Project            string              `json:"project,omitempty"`
	Chunk              int                 `json:"chunk"`
	TotalChunks        int                 `json:"total_chunks"`
	TotalLines         int                 `json:"total_lines"`
	TranscriptRevision string              `json:"transcript_revision,omitempty"`
	MatchedBlocks      int                 `json:"matched_blocks"`
	Matches            []vcc.AdaptiveMatch `json:"matches,omitempty"`
	Content            string              `json:"content"`
	Truncated          bool                `json:"truncated,omitempty"`
}

type searchVCCAdaptiveOut struct {
	EffectiveMode string                  `json:"effective_mode"`
	Note          string                  `json:"note,omitempty"`
	Results       []vccAdaptiveSessionHit `json:"results"`
	Omitted       int                     `json:"omitted,omitempty"`
}

func (t *toolset) searchVCCAdaptive(
	ctx context.Context, _ *mcp.CallToolRequest, in searchVCCAdaptiveIn,
) (*mcp.CallToolResult, searchVCCAdaptiveOut, error) {
	if strings.TrimSpace(in.Query) == "" {
		return nil, searchVCCAdaptiveOut{}, errors.New("query is required")
	}
	hasNonMessageSource := false
	for _, s := range in.Sources {
		lower := strings.ToLower(strings.TrimSpace(s))
		if lower != "" && lower != "messages" && lower != "message" {
			hasNonMessageSource = true
			break
		}
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		if hasNonMessageSource {
			mode = "substring"
		} else {
			mode = "hybrid"
		}
	}
	switch mode {
	case "hybrid", "semantic", "fts", "substring", "regex":
	default:
		return nil, searchVCCAdaptiveOut{}, fmt.Errorf("invalid mode %q: want hybrid, semantic, fts, substring, or regex", in.Mode)
	}

	modalityStr := strings.TrimSpace(in.Modality)
	if modalityStr == "" {
		if in.SessionID != "" {
			modalityStr = string(vcc.ModalityDocument)
		} else {
			modalityStr = string(vcc.ModalityIndex)
		}
	}
	modality, err := vcc.ParseModality(modalityStr)
	if err != nil {
		return nil, searchVCCAdaptiveOut{}, err
	}

	var re *regexp.Regexp
	if mode == "regex" {
		re, err = regexp.Compile(in.Query)
		if err != nil {
			return nil, searchVCCAdaptiveOut{}, fmt.Errorf("invalid regex: %w", err)
		}
	}

	limit := clampLimit(in.Limit, defaultVCCSearchSessions, maxVCCSearchSessions)
	resolvedSessionID := ""
	if in.SessionID != "" {
		detail, err := t.resolveSession(ctx, in.SessionID)
		if err != nil {
			return nil, searchVCCAdaptiveOut{}, err
		}
		resolvedSessionID = detail.ID
	}

	var (
		effectiveMode = mode
		note          string
		sessionOrder  []string
		grouped       = make(map[string][]db.ContentMatch)
	)

	if resolvedSessionID != "" && mode == "regex" {
		sessionOrder = []string{resolvedSessionID}
	} else {
		req := service.ContentSearchRequest{
			Pattern:          in.Query,
			Mode:             mode,
			KeywordFallback:  mode == "hybrid",
			Sources:          in.Sources,
			Scope:            in.Scope,
			Project:          in.Project,
			Agent:            in.Agent,
			SessionID:        resolvedSessionID,
			IncludeChildren:  in.Scope != "top",
			IncludeOneShot:   in.IncludeOneShot || resolvedSessionID != "",
			IncludeAutomated: in.IncludeAutomated || resolvedSessionID != "",
			Limit:            min(limit*10, maxContentSearchLimit),
		}
		if resolvedSessionID == "" {
			if in.CurrentSessionID != "" {
				excl, err := t.resolveOptionalSessionID(ctx, in.CurrentSessionID)
				if err != nil {
					return nil, searchVCCAdaptiveOut{}, err
				}
				req.ExcludeSessionIDs = []string{excl}
			} else if !in.IncludeActive {
				req.ExcludeActiveSince = t.clock().Add(-activeExclusionWindow).UTC().Format("2006-01-02T15:04:05Z07:00")
			}
		}
		searchCtx, cancel := service.ContentSearchContext(ctx, t.svc, req)
		defer cancel()
		res, err := t.svc.SearchContent(searchCtx, req)
		if err != nil {
			return nil, searchVCCAdaptiveOut{}, err
		}
		if res.EffectiveMode != "" {
			effectiveMode = res.EffectiveMode
		}
		note = res.Note
		for _, m := range res.Matches {
			if _, exists := grouped[m.SessionID]; !exists {
				if len(sessionOrder) >= limit {
					continue
				}
				sessionOrder = append(sessionOrder, m.SessionID)
			}
			grouped[m.SessionID] = append(grouped[m.SessionID], m)
		}
	}

	out := searchVCCAdaptiveOut{
		EffectiveMode: effectiveMode,
		Note:          note,
		Results:       make([]vccAdaptiveSessionHit, 0, len(sessionOrder)),
	}

	for _, sid := range sessionOrder {
		doc, err := t.loadVCCDocument(ctx, sid, in.Scope != "top")
		if err != nil {
			continue
		}
		var pred vcc.Predicate
		if mode == "regex" {
			pred = vcc.RegexPredicate(re, in.Sources)
		} else {
			pred = vcc.MatchPredicate(grouped[sid])
		}
		for i := len(doc.Chunks) - 1; i >= 0; i-- {
			chunk := &doc.Chunks[i]
			ar := vcc.RenderAdaptive(doc, chunk, pred, vcc.AdaptiveOptions{Modality: modality})
			if ar.MatchedBlocks == 0 {
				continue
			}
			hit := vccAdaptiveSessionHit{
				SessionID:          doc.Session.ID,
				Agent:              doc.Session.Agent,
				Project:            doc.Session.Project,
				Chunk:              ar.Chunk,
				TotalChunks:        ar.TotalChunks,
				TotalLines:         ar.TotalLines,
				TranscriptRevision: doc.TranscriptRevision,
				MatchedBlocks:      ar.MatchedBlocks,
				Matches:            ar.Matches,
				Content:            ar.Content,
			}
			out.Results = append(out.Results, hit)
			if !fitsResponse(ctx, out) {
				// Trim the latest hit's content or drop it to stay within MCP budget.
				last := &out.Results[len(out.Results)-1]
				budget := max(responseBudget(ctx)-responseSize(searchVCCAdaptiveOut{
					EffectiveMode: out.EffectiveMode,
					Note:          out.Note,
					Results:       out.Results[:len(out.Results)-1],
				})-512, 512)
				sliced, cut, _ := vcc.SliceLines(last.Content, 1, budget)
				last.Content = sliced
				last.Truncated = cut
				if !fitsResponse(ctx, out) && len(out.Results) > 1 {
					out.Results = out.Results[:len(out.Results)-1]
					out.Omitted++
				}
				return nil, out, nil
			}
		}
	}

	return nil, out, nil
}
