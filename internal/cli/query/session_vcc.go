// ABOUTME: `session vcc` subcommand group — View-oriented Conversation Compiler
// ABOUTME: views (brief, full, hybrid-adaptive), canonical line reads, and export.
package query

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/vcc"
)

func newSessionVCCCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vcc",
		Short: "Compile and navigate VCC views (brief, full, hybrid-adaptive) over archived sessions",
		Long: "View-oriented Conversation Compiler (VCC) over the normalized AgentsView archive. " +
			"Compiles any supported agent session into compaction-chunked Full and Brief views " +
			"sharing one canonical line-number coordinate system, projects hybrid/lexical search " +
			"hits into structure-preserving Adaptive views, and dereferences exact line ranges.",
		Example: "  agentsview session vcc view <id>\n" +
			"  agentsview session vcc read <id> 18-20,23-40\n" +
			"  agentsview session vcc search 'auth race condition' --hybrid\n" +
			"  agentsview session vcc compile <id> -o ./out",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newSessionVCCViewCommand(),
		newSessionVCCReadCommand(),
		newSessionVCCSearchCommand(),
		newSessionVCCCompileCommand(),
	)
	return cmd
}

type vccViewChunkOut struct {
	SessionID          string              `json:"session_id"`
	Agent              string              `json:"agent"`
	Project            string              `json:"project"`
	View               string              `json:"view"`
	Chunk              int                 `json:"chunk"`
	TotalChunks        int                 `json:"total_chunks"`
	TotalLines         int                 `json:"total_lines"`
	TranscriptRevision string              `json:"transcript_revision,omitempty"`
	EffectiveMode      string              `json:"effective_mode,omitempty"`
	Note               string              `json:"note,omitempty"`
	MatchedBlocks      int                 `json:"matched_blocks,omitempty"`
	Matches            []vcc.AdaptiveMatch `json:"matches,omitempty"`
	Content            string              `json:"content"`
}

func newSessionVCCViewCommand() *cobra.Command {
	var (
		viewName         string
		chunkSpec        string
		query            string
		modalityName     string
		in               string
		useHybrid        bool
		useSemantic      bool
		useFTS           bool
		useSubstring     bool
		useRegex         bool
		numbered         bool
		includeSidechain bool
		includeSystem    bool
		reveal           bool
		maxBlockLines    int
	)
	cmd := &cobra.Command{
		Use:   "view <id>",
		Short: "Render a VCC brief, full, or adaptive view for one session",
		Long: "Render a View-oriented Conversation Compiler (VCC) projection of one session. " +
			"Defaults to the latest compaction chunk's Brief view with canonical Full-view line refs. " +
			"Pass --query to project an Adaptive view using AgentsView's hybrid/semantic/FTS/substring/regex search.",
		Example: "  agentsview session vcc view <id>\n" +
			"  agentsview session vcc view <id> --view full --numbered\n" +
			"  agentsview session vcc view <id> --query 'mutex deadlock' --hybrid",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			sources := splitCSV(in)
			if query != "" && !cmd.Flags().Changed("view") {
				viewName = "adaptive"
			}
			viewName = strings.ToLower(strings.TrimSpace(viewName))
			if viewName == "" {
				viewName = "brief"
			}
			switch viewName {
			case "brief", "full", "adaptive":
			default:
				return cli.UsageError(fmt.Errorf("invalid --view %q", viewName), "use brief, full, or adaptive")
			}

			var mode string
			if viewName == "adaptive" {
				if strings.TrimSpace(query) == "" {
					return cli.UsageError(errors.New("--view adaptive requires --query"), "pass --query <pattern>")
				}
				var err error
				mode, err = resolveVCCSearchMode(cmd, useHybrid, useSemantic, useFTS, useSubstring, useRegex, sources)
				if err != nil {
					return err
				}
				if !cmd.Flags().Changed("chunk") {
					chunkSpec = "all"
				}
			}

			modality, err := vcc.ParseModality(modalityName)
			if err != nil {
				return cli.UsageError(err, "use --modality document or --modality index")
			}

			svc, cleanup, err := resolveVCCService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
			if err != nil {
				return err
			}

			doc, err := loadSessionVCCDocument(cmd.Context(), cmd, svc, id, vcc.CompileOptions{
				RevealSecrets:    reveal,
				IncludeSystem:    includeSystem,
				IncludeSidechain: includeSidechain,
			})
			if err != nil {
				return err
			}

			chunks, err := doc.SelectChunks(chunkSpec)
			if err != nil {
				return cli.ValidationError(err, "pass --chunk latest, all, or a 1-based chunk index")
			}

			var (
				pred          vcc.Predicate
				effectiveMode string
				searchNote    string
			)
			if viewName == "adaptive" {
				if mode == "regex" {
					re, err := regexp.Compile(query)
					if err != nil {
						return cli.ValidationError(fmt.Errorf("invalid regex: %w", err), "supply a valid RE2 regular expression")
					}
					pred = vcc.RegexPredicate(re, sources)
					effectiveMode = "regex"
				} else {
					req := service.ContentSearchRequest{
						Pattern:          query,
						Mode:             mode,
						KeywordFallback:  mode == "hybrid",
						Sources:          sources,
						SessionID:        id,
						IncludeChildren:  true,
						IncludeAutomated: true,
						IncludeOneShot:   true,
						Reveal:           reveal,
						Limit:            searchdb.MaxContentSearchLimit,
					}
					ctx, cancel := service.ContentSearchContext(cmd.Context(), svc, req)
					defer cancel()
					res, err := svc.SearchContent(ctx, req)
					if err != nil {
						return err
					}
					effectiveMode = res.EffectiveMode
					if effectiveMode == "" {
						effectiveMode = mode
					}
					searchNote = res.Note
					pred = vcc.MatchPredicate(res.Matches)
				}
			}

			if searchNote != "" && cli.OutputFormat(cmd) != "json" {
				fmt.Fprintln(cmd.ErrOrStderr(), cli.SanitizeTerminal(searchNote))
			}

			outputs := make([]vccViewChunkOut, 0, len(chunks))
			for _, chunk := range chunks {
				item := vccViewChunkOut{
					SessionID:          doc.Session.ID,
					Agent:              doc.Session.Agent,
					Project:            doc.Session.Project,
					View:               viewName,
					Chunk:              chunk.Index,
					TotalChunks:        chunk.TotalChunks,
					TotalLines:         chunk.TotalLines(),
					TranscriptRevision: doc.TranscriptRevision,
					EffectiveMode:      effectiveMode,
					Note:               searchNote,
				}
				switch viewName {
				case "brief":
					item.Content = vcc.RenderBrief(doc, chunk, vcc.BriefOptions{MaxBlockLines: maxBlockLines})
				case "full":
					item.Content = vcc.RenderFull(chunk, numbered)
				case "adaptive":
					ar := vcc.RenderAdaptive(doc, chunk, pred, vcc.AdaptiveOptions{Modality: modality})
					item.MatchedBlocks = ar.MatchedBlocks
					item.Matches = ar.Matches
					item.Content = ar.Content
				}
				outputs = append(outputs, item)
			}

			if cli.OutputFormat(cmd) == "json" {
				if len(outputs) == 1 && !strings.EqualFold(strings.TrimSpace(chunkSpec), "all") {
					return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), outputs[0])
				}
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), outputs)
			}

			w := cmd.OutOrStdout()
			printed := 0
			for _, out := range outputs {
				if viewName == "adaptive" && out.MatchedBlocks == 0 {
					continue
				}
				if printed > 0 {
					fmt.Fprint(w, "\n\n")
				}
				fmt.Fprintln(w, out.Content)
				printed++
			}
			if viewName == "adaptive" && printed == 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "No matching blocks in session %s.\n", cli.SanitizeTerminal(doc.Session.ID))
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&viewName, "view", "brief", "View to render: brief, full, or adaptive")
	flags.StringVar(&chunkSpec, "chunk", "latest", "Compaction chunk selector: latest, all, or 1-based chunk index")
	flags.StringVar(&query, "query", "", "Query for adaptive projection (switches default --view to adaptive)")
	flags.StringVar(&modalityName, "modality", "document", "Adaptive view modality: document or index")
	flags.StringVar(&in, "in", "", "Comma-separated sources for adaptive search: messages,thinking,tool_input,tool_result")
	flags.BoolVar(&useHybrid, "hybrid", false, "Hybrid semantic + FTS search for adaptive view")
	flags.BoolVar(&useSemantic, "semantic", false, "Semantic vector search for adaptive view")
	flags.BoolVar(&useFTS, "fts", false, "Full-text search for adaptive view")
	flags.BoolVar(&useSubstring, "substring", false, "Substring search for adaptive view")
	flags.BoolVar(&useRegex, "regex", false, "RE2 regex predicate directly over VCC IR nodes")
	flags.BoolVar(&numbered, "numbered", false, "Prefix Full-view lines with canonical 1-based line numbers")
	flags.BoolVar(&includeSidechain, "include-sidechain", false, "Include sidechain messages")
	flags.BoolVar(&includeSystem, "include-system", false, "Include non-compaction system messages")
	flags.BoolVar(&reveal, "reveal", false, "Show unredacted secret values")
	flags.IntVar(&maxBlockLines, "max-block-lines", 0, "Max lines per prose block in brief view (0 = default 40)")
	return cmd
}

type vccReadOut struct {
	SessionID          string          `json:"session_id"`
	Chunk              int             `json:"chunk"`
	TotalChunks        int             `json:"total_chunks"`
	TotalLines         int             `json:"total_lines"`
	TranscriptRevision string          `json:"transcript_revision,omitempty"`
	Ranges             []vcc.LineRange `json:"ranges"`
	Content            string          `json:"content"`
}

func newSessionVCCReadCommand() *cobra.Command {
	var (
		chunkNum         int
		contextLines     int
		includeSidechain bool
		includeSystem    bool
		reveal           bool
	)
	cmd := &cobra.Command{
		Use:   "read <id> <ranges>",
		Short: "Dereference canonical VCC line ranges from a session's Full view",
		Long: "Read exact 1-based line ranges (such as 18-20,23-40 or L18-20,23-40) " +
			"from a session's canonical VCC Full view.",
		Example: "  agentsview session vcc read <id> 18-20,23-40\n" +
			"  agentsview session vcc read <id> L120-155 --chunk 1 -C 3",
		Args:         cobra.ExactArgs(2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ranges, err := vcc.ParseLineRanges(args[1])
			if err != nil {
				return cli.ValidationError(err, "use 1-based ranges like 18-20,23-40 or L18-20")
			}

			svc, cleanup, err := resolveVCCService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
			if err != nil {
				return err
			}

			doc, err := loadSessionVCCDocument(cmd.Context(), cmd, svc, id, vcc.CompileOptions{
				RevealSecrets:    reveal,
				IncludeSystem:    includeSystem,
				IncludeSidechain: includeSidechain,
			})
			if err != nil {
				return err
			}

			chunk, err := doc.ChunkByNumber(chunkNum)
			if err != nil {
				return cli.ValidationError(err, "pass --chunk 0 for latest or 1..N")
			}

			res, err := vcc.ReadRanges(chunk, ranges, contextLines)
			if err != nil {
				return cli.ValidationError(err, "verify the chunk index and line range against the brief/adaptive view")
			}

			out := vccReadOut{
				SessionID:          doc.Session.ID,
				Chunk:              res.Chunk,
				TotalChunks:        res.TotalChunks,
				TotalLines:         res.TotalLines,
				TranscriptRevision: doc.TranscriptRevision,
				Ranges:             res.Ranges,
				Content:            res.Content,
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), out)
			}
			fmt.Fprintln(cmd.OutOrStdout(), out.Content)
			return nil
		},
	}

	flags := cmd.Flags()
	flags.IntVar(&chunkNum, "chunk", 0, "1-based compaction chunk index (0 = latest)")
	flags.IntVarP(&contextLines, "context", "C", 0, "Extra lines of surrounding context on each side")
	flags.BoolVar(&includeSidechain, "include-sidechain", false, "Include sidechain messages")
	flags.BoolVar(&includeSystem, "include-system", false, "Include non-compaction system messages")
	flags.BoolVar(&reveal, "reveal", false, "Show unredacted secret values")
	return cmd
}

type vccSearchSessionOut struct {
	SessionID          string              `json:"session_id"`
	Agent              string              `json:"agent"`
	Project            string              `json:"project"`
	Chunk              int                 `json:"chunk"`
	TotalChunks        int                 `json:"total_chunks"`
	TotalLines         int                 `json:"total_lines"`
	TranscriptRevision string              `json:"transcript_revision,omitempty"`
	MatchedBlocks      int                 `json:"matched_blocks"`
	Matches            []vcc.AdaptiveMatch `json:"matches,omitempty"`
	Content            string              `json:"content"`
}

type vccSearchOut struct {
	EffectiveMode string                `json:"effective_mode"`
	Note          string                `json:"note,omitempty"`
	Results       []vccSearchSessionOut `json:"results"`
}

func newSessionVCCSearchCommand() *cobra.Command {
	var (
		useHybrid        bool
		useSemantic      bool
		useFTS           bool
		useSubstring     bool
		useRegex         bool
		in               string
		scope            string
		modalityName     string
		project          string
		excludeProject   string
		agent            string
		since            string
		activeSince      string
		limitSessions    int
		includeChildren  bool
		includeAutomated bool
		includeOneShot   bool
		reveal           bool
	)
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search across harnesses and emit VCC Adaptive views with canonical line pointers",
		Long: "Run AgentsView cross-harness search (default: hybrid semantic + FTS with automatic keyword fallback, " +
			"or substring when --in targets tool_input/tool_result/thinking) and project each matching session " +
			"into a structure-preserving VCC Adaptive view with exact line refs for `session vcc read`.",
		Example: "  agentsview session vcc search 'mutex race condition'\n" +
			"  agentsview session vcc search 'ECONNREFUSED' --in tool_result --substring\n" +
			"  agentsview session vcc search 'compaction' --agent claude --modality document",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			sources := splitCSV(in)
			mode, err := resolveVCCSearchMode(cmd, useHybrid, useSemantic, useFTS, useSubstring, useRegex, sources)
			if err != nil {
				return err
			}
			if scope != "" && mode != "semantic" && mode != "hybrid" {
				if err := validateScopeFlag(scope, false, false); err != nil {
					return err
				}
			}
			modality, err := vcc.ParseModality(modalityName)
			if err != nil {
				return cli.UsageError(err, "use --modality document or --modality index")
			}
			activeSince, err = resolveSinceFlag(since, activeSince)
			if err != nil {
				return err
			}
			if limitSessions <= 0 {
				limitSessions = 5
			}

			svc, cleanup, err := resolveVCCService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			req := service.ContentSearchRequest{
				Pattern:          args[0],
				Mode:             mode,
				KeywordFallback:  mode == "hybrid",
				Sources:          sources,
				Project:          project,
				ExcludeProject:   excludeProject,
				Agent:            agent,
				ActiveSince:      activeSince,
				IncludeChildren:  includeChildren,
				IncludeAutomated: includeAutomated,
				IncludeOneShot:   includeOneShot,
				Scope:            scope,
				Reveal:           reveal,
				Limit:            min(limitSessions*10, searchdb.MaxContentSearchLimit),
			}
			ctx, cancel := service.ContentSearchContext(cmd.Context(), svc, req)
			defer cancel()
			searchRes, err := svc.SearchContent(ctx, req)
			if err != nil {
				return err
			}

			// Group hits by session preserving hit rank order.
			var sessionOrder []string
			grouped := make(map[string][]db.ContentMatch)
			for _, m := range searchRes.Matches {
				if _, exists := grouped[m.SessionID]; !exists {
					if len(sessionOrder) >= limitSessions {
						continue
					}
					sessionOrder = append(sessionOrder, m.SessionID)
				}
				grouped[m.SessionID] = append(grouped[m.SessionID], m)
			}

			var re *regexp.Regexp
			if mode == "regex" {
				re, err = regexp.Compile(args[0])
				if err != nil {
					return cli.ValidationError(fmt.Errorf("invalid regex: %w", err), "supply a valid RE2 regular expression")
				}
			}

			results := make([]vccSearchSessionOut, 0, len(sessionOrder))
			for _, sid := range sessionOrder {
				doc, err := loadSessionVCCDocument(cmd.Context(), cmd, svc, sid, vcc.CompileOptions{
					RevealSecrets:    reveal,
					IncludeSidechain: scope != "top",
				})
				if err != nil {
					continue
				}
				var pred vcc.Predicate
				if mode == "regex" {
					pred = vcc.RegexPredicate(re, sources)
				} else {
					pred = vcc.MatchPredicate(grouped[sid])
				}
				for i := len(doc.Chunks) - 1; i >= 0; i-- {
					chunk := &doc.Chunks[i]
					ar := vcc.RenderAdaptive(doc, chunk, pred, vcc.AdaptiveOptions{Modality: modality})
					if ar.MatchedBlocks == 0 {
						continue
					}
					results = append(results, vccSearchSessionOut{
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
					})
				}
			}

			effectiveMode := searchRes.EffectiveMode
			if effectiveMode == "" {
				effectiveMode = mode
			}
			out := vccSearchOut{
				EffectiveMode: effectiveMode,
				Note:          searchRes.Note,
				Results:       results,
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), out)
			}
			if out.Note != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), cli.SanitizeTerminal(out.Note))
			}
			if len(out.Results) == 0 {
				fmt.Fprintln(cmd.ErrOrStderr(), "No matching VCC blocks found.")
				return nil
			}
			w := cmd.OutOrStdout()
			for i, item := range out.Results {
				if i > 0 {
					fmt.Fprint(w, "\n\n")
				}
				fmt.Fprintln(w, item.Content)
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.BoolVar(&useHybrid, "hybrid", false, "Hybrid semantic + FTS search (default for message search)")
	flags.BoolVar(&useSemantic, "semantic", false, "Semantic vector search")
	flags.BoolVar(&useFTS, "fts", false, "Full-text FTS5 search")
	flags.BoolVar(&useSubstring, "substring", false, "Substring search across sources")
	flags.BoolVar(&useRegex, "regex", false, "RE2 regex search across sources")
	flags.StringVar(&in, "in", "", "Comma-separated sources: messages,thinking,tool_input,tool_result")
	flags.StringVar(&scope, "scope", "", "Result scope for semantic/hybrid: top, all, or subordinate")
	flags.StringVar(&modalityName, "modality", "index", "Adaptive view modality: index or document")
	flags.StringVar(&project, "project", "", "Filter by project name")
	flags.StringVar(&excludeProject, "exclude-project", "", "Exclude project")
	flags.StringVar(&agent, "agent", "", "Filter by agent (e.g. claude, codex, omp)")
	flags.StringVar(&since, "since", "", "Relative time window (e.g. 7d, 24h)")
	flags.StringVar(&activeSince, "active-since", "", "Only sessions active since RFC3339 timestamp")
	flags.IntVar(&limitSessions, "limit", 5, "Maximum matching sessions to project")
	flags.BoolVar(&includeChildren, "include-children", false, "Include child/subagent sessions")
	flags.BoolVar(&includeAutomated, "include-automated", false, "Include automated sessions")
	flags.BoolVar(&includeOneShot, "include-one-shot", false, "Include one-shot sessions")
	flags.BoolVar(&reveal, "reveal", false, "Show unredacted secret values")
	return cmd
}

type vccCompiledFileOut struct {
	Chunk     int    `json:"chunk"`
	FullPath  string `json:"full_path"`
	BriefPath string `json:"brief_path"`
	Lines     int    `json:"lines"`
}

func newSessionVCCCompileCommand() *cobra.Command {
	var (
		outputDir        string
		chunkSpec        string
		includeSidechain bool
		includeSystem    bool
		reveal           bool
	)
	cmd := &cobra.Command{
		Use:   "compile <id>",
		Short: "Export canonical .txt (Full) and .min.txt (Brief) VCC files to a directory",
		Long: "Explicitly compile one session into canonical .txt (Full) and .min.txt (Brief) " +
			"files on disk, splitting compaction boundaries into numbered chunks.",
		Example:      "  agentsview session vcc compile <id> -o ./vcc-out",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(outputDir) == "" {
				return cli.UsageError(errors.New("-o/--output-dir is required"), "pass -o <directory>")
			}
			if err := os.MkdirAll(outputDir, 0o755); err != nil {
				return fmt.Errorf("creating output directory: %w", err)
			}

			svc, cleanup, err := resolveVCCService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
			if err != nil {
				return err
			}

			doc, err := loadSessionVCCDocument(cmd.Context(), cmd, svc, id, vcc.CompileOptions{
				RevealSecrets:    reveal,
				IncludeSystem:    includeSystem,
				IncludeSidechain: includeSidechain,
			})
			if err != nil {
				return err
			}

			chunks, err := doc.SelectChunks(chunkSpec)
			if err != nil {
				return cli.ValidationError(err, "pass --chunk all, latest, or 1..N")
			}

			safeStem := sanitizeFilenameStem(doc.Session.ID)
			written := make([]vccCompiledFileOut, 0, len(chunks))
			for _, chunk := range chunks {
				stem := safeStem
				if doc.TotalChunks() > 1 {
					stem = fmt.Sprintf("%s_c%d", safeStem, chunk.Index)
				}
				fullPath := filepath.Join(outputDir, stem+".txt")
				briefPath := filepath.Join(outputDir, stem+".min.txt")
				fullText := vcc.RenderFull(chunk, false) + "\n"
				briefText := vcc.RenderBrief(doc, chunk, vcc.BriefOptions{}) + "\n"
				if err := writeFileAtomic(fullPath, []byte(fullText)); err != nil {
					return err
				}
				if err := writeFileAtomic(briefPath, []byte(briefText)); err != nil {
					return err
				}
				written = append(written, vccCompiledFileOut{
					Chunk:     chunk.Index,
					FullPath:  fullPath,
					BriefPath: briefPath,
					Lines:     chunk.TotalLines(),
				})
			}

			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), written)
			}
			for _, item := range written {
				fmt.Fprintf(cmd.OutOrStdout(), "chunk %d (%d lines):\n  full:  %s\n  brief: %s\n",
					item.Chunk, item.Lines, item.FullPath, item.BriefPath)
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVarP(&outputDir, "output-dir", "o", "", "Directory to write .txt and .min.txt files (required)")
	flags.StringVar(&chunkSpec, "chunk", "all", "Compaction chunk selector: all, latest, or 1-based chunk index")
	flags.BoolVar(&includeSidechain, "include-sidechain", false, "Include sidechain messages")
	flags.BoolVar(&includeSystem, "include-system", false, "Include non-compaction system messages")
	flags.BoolVar(&reveal, "reveal", false, "Show unredacted secret values")
	return cmd
}

func resolveVCCService(
	cmd *cobra.Command,
) (service.SessionService, func(), error) {
	svc, cleanup, err := resolveSavedReadService(cmd)
	if err == nil {
		return svc, cleanup, nil
	}
	remote, _ := cmd.Flags().GetString("server")
	if strings.TrimSpace(remote) != "" || PgReadRequested(cmd) || !daemonctl.DaemonAutostartDisabled() {
		return nil, nil, err
	}
	cfg, cfgErr := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if cfgErr != nil {
		return nil, nil, err
	}
	database, dbErr := daemonctl.OpenReadOnlyDB(cmd.Context(), cfg)
	if dbErr != nil {
		return nil, nil, err
	}
	return service.NewDirectBackend(database, nil), func() { _ = database.Close() }, nil
}

func loadSessionVCCDocument(
	ctx context.Context,
	cmd *cobra.Command,
	svc service.SessionService,
	sessionID string,
	opts vcc.CompileOptions,
) (*vcc.Document, error) {
	remote, _ := cmd.Flags().GetString("server")
	if strings.TrimSpace(remote) == "" && !PgReadRequested(cmd) {
		if cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal); err == nil {
			if database, err := daemonctl.OpenReadOnlyDB(ctx, cfg); err == nil {
				defer database.Close()
				doc, loadErr := vcc.LoadFromDB(ctx, database.DB, sessionID, opts)
				if loadErr == nil {
					return doc, nil
				}
			}
		}
	}
	return vcc.LoadFromService(ctx, svc, sessionID, opts)
}

func resolveVCCSearchMode(
	cmd *cobra.Command,
	useHybrid, useSemantic, useFTS, useSubstring, useRegex bool,
	sources []string,
) (string, error) {
	count := 0
	for _, b := range []bool{useHybrid, useSemantic, useFTS, useSubstring, useRegex} {
		if b {
			count++
		}
	}
	if count > 1 {
		return "", cli.UsageError(errors.New("--hybrid, --semantic, --fts, --substring, and --regex are mutually exclusive"), "choose one search mode")
	}
	hasNonMessageSource := false
	for _, s := range sources {
		if s != "messages" && s != "message" {
			hasNonMessageSource = true
			break
		}
	}
	if count == 0 {
		if hasNonMessageSource {
			return "substring", nil
		}
		// Default to hybrid (which fails open to keyword/FTS when embeddings aren't configured),
		// and mark --hybrid on the flag set so resolveService enables config.ScopeVector.
		_ = cmd.Flags().Set("hybrid", "true")
		return "hybrid", nil
	}
	switch {
	case useRegex:
		return "regex", nil
	case useSubstring:
		return "substring", nil
	case useFTS:
		if hasNonMessageSource {
			return "", cli.UsageError(errors.New("--fts searches messages only; drop --in or use --substring/--regex"), "")
		}
		return "fts", nil
	case useSemantic:
		if hasNonMessageSource {
			return "", cli.UsageError(errors.New("--semantic searches messages only; drop --in or use --substring/--regex"), "")
		}
		return "semantic", nil
	default:
		if hasNonMessageSource {
			return "", cli.UsageError(errors.New("--hybrid searches messages only; drop --in or use --substring/--regex"), "")
		}
		return "hybrid", nil
	}
}

func splitCSV(raw string) []string {
	var out []string
	for item := range strings.SplitSeq(raw, ",") {
		if s := strings.TrimSpace(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func sanitizeFilenameStem(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".vcc-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("renaming %s: %w", path, err)
	}
	cleanup = false
	return nil
}
