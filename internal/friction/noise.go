package friction

import (
	"regexp"
	"strings"
)

// bareTimeoutRe is jilog detectors.rs:326. RE2 \d is ASCII-only (Rust's is
// Unicode); pinned by TestBareTimeoutDigitClass.
var bareTimeoutRe = regexp.MustCompile(`(?i)^command timed out after \d+ seconds?\.?$`)

// isExpectedNoise adapts jilog's content-free bash rule (detectors.rs:279-488,
// jilog#42fd) to plain-text results: a failed bash call whose text is blank
// or only the timeout sentence carries no diagnostic. Anything else is
// emitted.
func isExpectedNoise(toolName, text string) bool {
	if toolName != "bash" {
		return false
	}
	t := strings.TrimSpace(text)
	return t == "" || bareTimeoutRe.MatchString(t)
}

// IsToolRefusalText reports whether a failed tool result's text is a
// user-initiated refusal or interruption rather than a tool failure. Producers
// such as Claude Code record permission refusals and plan-mode comments as
// errored tool results carrying the user's own words, so Friction Log treats
// them as interruptions instead of fileable errors.
func IsToolRefusalText(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "The user doesn't want to proceed with this tool use") ||
		strings.HasPrefix(t, "The user doesn't want to take this action right now") ||
		strings.HasPrefix(t, "[Request interrupted by user")
}

// isToolRefusal reports whether a failed tool call represents a user-initiated
// refusal or interruption, either by explicit provider status ("denied") or by
// known refusal result text.
func isToolRefusal(eventStatus, text string) bool {
	return eventStatus == "denied" || IsToolRefusalText(text)
}
