package vcc

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// SectionSeparator matches VCC's canonical full-view section boundary.
const SectionSeparator = "══════════════════════════════"

var (
	ansiRE    = regexp.MustCompile(`\x1B(?:[@-Z\\-_]|\[[0-?]*[ -/]*[@-~])`)
	ctrlRE    = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f-\x9f]`)
	dataURLRE = regexp.MustCompile(`data:([A-Za-z0-9.+-]+/[A-Za-z0-9.+-]+);base64,([A-Za-z0-9+/=\s]{256,})`)
	longB64RE = regexp.MustCompile(`[A-Za-z0-9+/=]{1000,}`)
)

// toolSummaryFields maps common coding-agent tool names to their primary display argument.
var toolSummaryFields = map[string]string{
	"Read":               "file_path",
	"Edit":               "file_path",
	"Write":              "file_path",
	"MultiEdit":          "file_path",
	"Glob":               "pattern",
	"Grep":               "pattern",
	"Agent":              "description",
	"Task":               "description",
	"Skill":              "skill",
	"WebFetch":           "url",
	"WebSearch":          "query",
	"read":               "path",
	"edit":               "path",
	"write":              "path",
	"find":               "pattern",
	"search":             "pattern",
	"web_search":         "query",
	"task":               "description",
	"skill":              "skill",
	"exec_command":       "cmd",
	"write_stdin":        "chars",
	"spawn_agent":        "message",
	"send_input":         "message",
	"wait_agent":         "target",
	"close_agent":        "target",
	"view_image":         "path",
	"request_user_input": "questions",
	"read_file":          "path",
	"write_file":         "path",
	"edit_file":          "path",
	"multi_edit":         "path",
	"list_files":         "path",
	"grep":               "pattern",
	"run_command":        "CommandLine",
	"shell":              "command",
}

// Sanitize removes carriage returns, ANSI escape sequences, and control bytes.
func Sanitize(text string) string {
	if text == "" {
		return text
	}
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(text, "\r", "")
	}
	if strings.ContainsRune(text, '\x1b') {
		text = ansiRE.ReplaceAllString(text, "")
	}
	return ctrlRE.ReplaceAllString(text, "")
}

// PreprocessToolText sanitizes tool output and strips Claude Read `digits→` prefixes.
func PreprocessToolText(text, toolName string) string {
	text = Sanitize(text)
	if toolName != "Read" || !strings.Contains(text, "→") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if head, tail, ok := strings.Cut(line, "→"); ok {
			trimmed := strings.TrimSpace(head)
			if trimmed != "" && isAllASCII(trimmed) {
				if _, err := strconv.Atoi(trimmed); err == nil {
					lines[i] = tail
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func isAllASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ShortID returns the trailing 6 characters of a tool call ID when longer than 6.
func ShortID(id string) string {
	if len(id) > 6 {
		return id[len(id)-6:]
	}
	return id
}

// RedactDisplayBlobs elides embedded base64 payloads for readable search/line output.
func RedactDisplayBlobs(line string) string {
	if len(line) < 256 {
		return line
	}
	line = dataURLRE.ReplaceAllStringFunc(line, func(match string) string {
		sub := dataURLRE.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		payload := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
				return -1
			}
			return r
		}, sub[2])
		return fmt.Sprintf("data:%s;base64,[omitted %d base64 chars]", sub[1], len(payload))
	})
	if len(line) < 1024 {
		return line
	}
	return longB64RE.ReplaceAllStringFunc(line, func(token string) string {
		if !looksLikeBase64Blob(token) {
			return token
		}
		return fmt.Sprintf("[omitted %d base64-like chars]", len(token))
	})
}

func looksLikeBase64Blob(token string) bool {
	if len(token) < 1024 {
		return false
	}
	stripped := strings.TrimRight(token, "=")
	if stripped == "" {
		return false
	}
	var hasLower, hasUpper, hasDigit, hasSym bool
	for i := 0; i < len(stripped); i++ {
		c := stripped[i]
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
		case c >= 'A' && c <= 'Z':
			hasUpper = true
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '+' || c == '/':
			hasSym = true
		}
	}
	kinds := 0
	for _, b := range []bool{hasLower, hasUpper, hasDigit, hasSym} {
		if b {
			kinds++
		}
	}
	return kinds >= 3
}

// FormatInputJSON renders a JSON tool-call input as deterministic YAML-like block-indented lines.
func FormatInputJSON(raw string) []string {
	trimmed := strings.TrimSpace(Sanitize(raw))
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return strings.Split(trimmed, "\n")
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return strings.Split(trimmed, "\n")
	}
	if len(m) == 0 {
		return nil
	}
	var lines []string
	emitMap(&lines, m, 0)
	return lines
}

func emitMap(lines *[]string, m map[string]any, indent int) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	prefix := strings.Repeat(" ", indent)
	for _, k := range keys {
		v := m[k]
		switch typed := v.(type) {
		case map[string]any:
			*lines = append(*lines, prefix+k+":")
			emitMap(lines, typed, indent+2)
		case []any:
			*lines = append(*lines, prefix+k+":")
			for _, item := range typed {
				if sub, ok := item.(map[string]any); ok {
					*lines = append(*lines, prefix+"  -")
					emitMap(lines, sub, indent+4)
				} else {
					*lines = append(*lines, prefix+"  - "+formatScalar(item))
				}
			}
		default:
			text := Sanitize(formatScalar(v))
			if strings.ContainsRune(text, '\n') {
				*lines = append(*lines, prefix+k+": |")
				childPrefix := strings.Repeat(" ", indent+2)
				for _, l := range strings.Split(text, "\n") {
					if l == "" {
						*lines = append(*lines, "")
					} else {
						*lines = append(*lines, childPrefix+l)
					}
				}
			} else {
				*lines = append(*lines, prefix+k+": "+text)
			}
		}
	}
}

func formatScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

// ToolSummary returns a concise Brief-view bullet label for a tool call.
func ToolSummary(name, inputJSON string) string {
	var parsed map[string]any
	if strings.TrimSpace(inputJSON) != "" {
		_ = json.Unmarshal([]byte(inputJSON), &parsed)
	}
	if parsed != nil {
		if field, ok := toolSummaryFields[name]; ok {
			if v, exists := parsed[field]; exists {
				s := compactSummaryVal(formatScalar(v), 72)
				if s != "" {
					return fmt.Sprintf("* %s %q", name, s)
				}
			}
		}
		if name == "Bash" || name == "bash" {
			if desc := strings.TrimSpace(formatScalar(parsed["description"])); desc != "" && parsed["description"] != nil {
				return fmt.Sprintf("* %s %q", name, compactSummaryVal(desc, 72))
			}
			if cmd := strings.TrimSpace(formatScalar(parsed["command"])); cmd != "" && parsed["command"] != nil {
				return fmt.Sprintf("* %s %q", name, compactSummaryVal(cmd, 60))
			}
		}
		// Generic fallback for unknown tools with common path/query/command keys.
		for _, fallbackKey := range []string{"file_path", "path", "command", "cmd", "query", "pattern", "description", "url"} {
			if v, exists := parsed[fallbackKey]; exists && v != nil {
				s := compactSummaryVal(formatScalar(v), 60)
				if s != "" {
					return fmt.Sprintf("* %s %q", name, s)
				}
			}
		}
	}
	return "* " + name
}

func compactSummaryVal(s string, maxRunes int) string {
	s = strings.TrimSpace(Sanitize(s))
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx]) + " ..."
	}
	runes := []rune(s)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-3]) + "..."
	}
	return s
}

// StripInlineBlocks removes agentsview's inlined [Thinking]...[/Thinking] and
// [Tool: ...] lines from msg.Content when DialogueText is absent (e.g., remote HTTP reads).
func StripInlineBlocks(content string) string {
	if content == "" {
		return ""
	}
	var out []string
	inThinking := false
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r", ""), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "[Thinking]" {
			inThinking = true
			continue
		}
		if inThinking {
			if trimmed == "[/Thinking]" {
				inThinking = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "[Tool: ") && strings.HasSuffix(trimmed, "]") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// FormatLineRef formats a single node's line span as Lstart-Lend (or Lstart if single line).
func FormatLineRef(start, end int) string {
	if start <= 0 {
		return ""
	}
	if end <= start {
		return fmt.Sprintf("L%d", start)
	}
	return fmt.Sprintf("L%d-%d", start, end)
}

// FormatPairedLineRef formats call + optional result line spans (e.g., "L18-20,23-40").
func FormatPairedLineRef(callStart, callEnd, resStart, resEnd int) string {
	if callStart <= 0 && resStart <= 0 {
		return ""
	}
	var parts []string
	if callStart > 0 {
		if callEnd <= callStart {
			parts = append(parts, strconv.Itoa(callStart))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", callStart, callEnd))
		}
	}
	if resStart > 0 {
		if resEnd <= resStart {
			parts = append(parts, strconv.Itoa(resStart))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", resStart, resEnd))
		}
	}
	return "L" + strings.Join(parts, ",")
}
