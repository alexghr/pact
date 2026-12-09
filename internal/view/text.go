package view

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const previewMaxRunes = 80

// PreviewText collapses whitespace to single spaces and truncates text to at
// most limit runes, appending an ellipsis when truncated.
func PreviewText(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	normalized := strings.Join(strings.Fields(text), " ")
	runes := []rune(normalized)
	if len(runes) <= limit {
		return normalized
	}
	return strings.TrimRight(string(runes[:limit-1]), " ") + "…"
}

// sanitizeText escapes invalid bytes and non-printable runes. Inline callers
// collapse whitespace afterward; multiline fields keep only newlines and tabs
// as layout controls.
func sanitizeText(raw string, multiline bool) string {
	if multiline {
		raw = strings.ReplaceAll(raw, "\r\n", "\n")
	}

	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "\\x%02x", raw[i])
			i++
			continue
		}
		i += size

		keepSpace := unicode.IsSpace(r)
		if multiline {
			keepSpace = r == '\n' || r == '\t'
		}
		if keepSpace || unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		escaped := strconv.QuoteRune(r)
		b.WriteString(escaped[1 : len(escaped)-1])
	}
	return b.String()
}
