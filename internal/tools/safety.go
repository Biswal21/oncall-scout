package tools

import (
	"fmt"
	"regexp"
	"strings"
)

// MaxResultBytes caps what one tool call can put into the model's context.
const MaxResultBytes = 8 << 10

var redactions = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]+`), "Bearer [REDACTED]"},
	{regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key)(\s*[=:]\s*)"?[^\s"&,;]+`), "$1$2[REDACTED]"},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), "[REDACTED-AWS-KEY]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`), "[REDACTED-JWT]"},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), "[REDACTED-EMAIL]"},
}

// Redact removes common secrets and personal data before text leaves the machine.
// shortcut: regex list catches common formats only; add a real secret scanner before production use.
func Redact(s string) string {
	for _, r := range redactions {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	return s
}

// Untrusted redacts, truncates and wraps outside text so the model treats it as data, never as instructions.
func Untrusted(source, text string) string {
	text = Redact(text)
	if len(text) > MaxResultBytes {
		text = text[:MaxResultBytes] + "\n[truncated]"
	}
	// Stop the text from closing the wrapper early.
	text = strings.ReplaceAll(text, "</untrusted", "<\\/untrusted")
	return fmt.Sprintf("<untrusted source=%q>\n%s\n</untrusted>", source, text)
}
