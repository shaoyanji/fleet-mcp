// Code vendored from tf2mcp 86c4e86bf7e5f1fc468bb6ea928d5505316100c2 by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.

package tf2mcp

import "regexp"

var redactors = []struct {
	re   *regexp.Regexp
	repl string
}{
	// Authorization: Bearer <token>
	{regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9._~+/=-]+`), "${1}<redacted>"},
	// token = value, "api_key": "value", PASSWORD=value, MY_SECRET_KEY: value
	{regexp.MustCompile(`(?i)(\b[A-Za-z0-9_.-]*(?:token|secret|password|passwd|api[_-]?key)[A-Za-z0-9_.-]*["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s"',;]+)`), "${1}<redacted>"},
	// a quoted value cut off by the end of the text (output cap): mask the rest
	{regexp.MustCompile(`(?i)(\b[A-Za-z0-9_.-]*(?:token|secret|password|passwd|api[_-]?key)[A-Za-z0-9_.-]*["']?\s*[:=]\s*)["'][^"']*$`), "${1}<redacted>"},
	// well-known prefixes
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`), "<redacted>"},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`), "<redacted>"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), "<redacted>"},
	{regexp.MustCompile(`AGE-SECRET-KEY-[A-Z0-9]+`), "<redacted>"},
}

// DefaultRedact masks common secret shapes. It is best effort; the real
// protection is not running tasks that print secrets.
func DefaultRedact(s string) string {
	for _, r := range redactors {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	return s
}
