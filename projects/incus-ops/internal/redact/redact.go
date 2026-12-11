// Package redact removes secret material from operator-facing error text
// before it reaches logs, status files or command output.
package redact

import (
	"regexp"
	"strings"
	"unicode"
)

// MaxDetail bounds a published single-line detail.
const MaxDetail = 512

var (
	pemBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----.*?(?:-----END [A-Z0-9 ]+-----|$)`)
	userinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s@]+@`)
	scheme   = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]{8,}`)
	assigned = regexp.MustCompile(`(?i)\b([a-z0-9_-]*(?:token|password|passwd|secret|apikey|api_key|private_key|credential)s?)(\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`)
)

// Text replaces PEM blocks, URL credentials, authorization values and
// key=value assignments of secret-like names in s.
func Text(s string) string {
	s = pemBlock.ReplaceAllString(s, "[REDACTED PEM]")
	s = userinfo.ReplaceAllString(s, "${1}[REDACTED]@")
	s = scheme.ReplaceAllString(s, "${1} [REDACTED]")
	return assigned.ReplaceAllString(s, "${1}${2}[REDACTED]")
}

// Detail renders err as a redacted, single-line text of at most MaxDetail
// bytes. A nil error has no detail.
func Detail(err error) string {
	if err == nil {
		return ""
	}
	text := strings.Join(strings.FieldsFunc(Text(err.Error()), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if len(text) <= MaxDetail {
		return text
	}
	cut := MaxDetail - len("…")
	for cut > 0 && !utf8Start(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
