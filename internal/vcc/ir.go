package vcc

import (
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// BlockType identifies the semantic role of a canonical VCC transcript node.
type BlockType string

const (
	BlockUser       BlockType = "user"
	BlockAssistant  BlockType = "assistant"
	BlockThinking   BlockType = "thinking"
	BlockToolCall   BlockType = "tool_call"
	BlockToolResult BlockType = "tool_result"
	BlockToolError  BlockType = "tool_error"
	BlockCompaction BlockType = "compaction"
	BlockMeta       BlockType = "meta"
)

// Node is one lowered IR block inside a compiled compaction chunk.
// StartLine and EndLine are 1-based inclusive line coordinates in Chunk.FullLines,
// assigned once during compilation and never renumbered.
type Node struct {
	Type              BlockType
	Ordinal           int
	Section           int
	BlockIdx          int
	Searchable        bool
	Role              string
	ToolName          string
	ToolUseID         string
	ToolSummary       string
	ToolError         bool
	SubagentSessionID string
	Lines             []string
	StartLine         int
	EndLine           int
}

// Chunk is one compaction-bounded segment of a session.
// Index is 1-based; higher indices are newer.
type Chunk struct {
	Index        int
	TotalChunks  int
	StartOrdinal int
	EndOrdinal   int
	Nodes        []Node
	FullLines    []string
}

// TotalLines returns the canonical line count of this chunk's Full view.
func (c *Chunk) TotalLines() int {
	if c == nil {
		return 0
	}
	return len(c.FullLines)
}

// Document is the compiled VCC representation of one session.
type Document struct {
	Session            db.Session
	TranscriptRevision string
	Chunks             []Chunk
}

// TotalChunks returns the number of compaction chunks in the document.
func (d *Document) TotalChunks() int {
	if d == nil {
		return 0
	}
	return len(d.Chunks)
}

// ChunkByNumber returns the 1-based chunk, or the newest chunk when n <= 0.
func (d *Document) ChunkByNumber(n int) (*Chunk, error) {
	if d == nil || len(d.Chunks) == 0 {
		return nil, fmt.Errorf("session has no compiled chunks")
	}
	if n <= 0 {
		return &d.Chunks[len(d.Chunks)-1], nil
	}
	if n > len(d.Chunks) {
		return nil, fmt.Errorf("chunk %d out of range (session has %d chunk(s))", n, len(d.Chunks))
	}
	return &d.Chunks[n-1], nil
}

// SelectChunks resolves "latest", "all", or a 1-based chunk number.
func (d *Document) SelectChunks(spec string) ([]*Chunk, error) {
	if d == nil || len(d.Chunks) == 0 {
		return nil, fmt.Errorf("session has no compiled chunks")
	}
	s := strings.TrimSpace(strings.ToLower(spec))
	switch s {
	case "", "latest":
		return []*Chunk{&d.Chunks[len(d.Chunks)-1]}, nil
	case "all":
		out := make([]*Chunk, len(d.Chunks))
		for i := range d.Chunks {
			out[i] = &d.Chunks[i]
		}
		return out, nil
	default:
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid chunk selector %q: want latest, all, or 1..%d", spec, len(d.Chunks))
		}
		c, err := d.ChunkByNumber(n)
		if err != nil {
			return nil, err
		}
		return []*Chunk{c}, nil
	}
}

// CompileOptions configures lowering from db.Message rows into a VCC Document.
type CompileOptions struct {
	RevealSecrets    bool
	IncludeSystem    bool
	IncludeSidechain bool
}

// BriefOptions configures RenderBrief.
type BriefOptions struct {
	// MaxBlockLines truncates individual user/assistant prose blocks beyond
	// this many lines with a pointer to the canonical Full view. Zero uses default (40).
	MaxBlockLines int
	// HideThinkingRefs omits `* thinking (Lstart-Lend)` summary markers when true.
	HideThinkingRefs bool
}

// AdaptiveModality selects how RenderAdaptive arranges matching blocks.
type AdaptiveModality string

const (
	ModalityDocument AdaptiveModality = "document"
	ModalityIndex    AdaptiveModality = "index"
)

// ParseModality parses "document" or "index" (empty defaults to document).
func ParseModality(s string) (AdaptiveModality, error) {
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "", string(ModalityDocument):
		return ModalityDocument, nil
	case string(ModalityIndex):
		return ModalityIndex, nil
	default:
		return "", fmt.Errorf("invalid modality %q: want document or index", s)
	}
}

// AdaptiveOptions configures RenderAdaptive.
type AdaptiveOptions struct {
	Modality        AdaptiveModality
	MaxLinesPerNode int // default 12; <=0 uses default
}

// AdaptiveMatch records one matched block in an Adaptive view.
type AdaptiveMatch struct {
	BlockType    BlockType `json:"block_type"`
	Ordinal      int       `json:"ordinal"`
	ToolName     string    `json:"tool_name,omitempty"`
	StartLine    int       `json:"start_line"`
	EndLine      int       `json:"end_line"`
	Ref          string    `json:"ref"`
	Score        *float64  `json:"score,omitempty"`
	MatchedLines []int     `json:"matched_lines,omitempty"`
}

// AdaptiveResult is the output of RenderAdaptive for one chunk.
type AdaptiveResult struct {
	Chunk         int             `json:"chunk"`
	TotalChunks   int             `json:"total_chunks"`
	TotalLines    int             `json:"total_lines"`
	MatchedBlocks int             `json:"matched_blocks"`
	Matches       []AdaptiveMatch `json:"matches,omitempty"`
	Content       string          `json:"content"`
}

// LineRange is a 1-based inclusive range of lines in a chunk's Full view.
type LineRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// ReadResult is the output of ReadRanges.
type ReadResult struct {
	Chunk       int         `json:"chunk"`
	TotalChunks int         `json:"total_chunks"`
	TotalLines  int         `json:"total_lines"`
	Ranges      []LineRange `json:"ranges"`
	Content     string      `json:"content"`
}
