package textutil

import (
	"fmt"
	"strings"
	"unicode"
)

// Visible writes the characters of a line of code that a reader wouldn't see
// as escapes: control characters other than a tab ("\\r"), and the ones that
// show as nothing or reorder what's around them ("\\u{202E}"). A model shown
// the code then sees that they are there (VisibleNote says what they mean).
func Visible(s string) string {
	if strings.IndexFunc(s, hidden) < 0 {
		return s
	}
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r == '\r':
			sb.WriteString(`\r`)
		case hidden(r):
			fmt.Fprintf(&sb, `\u{%04X}`, r)
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// VisibleNote tells a model what Visible's escapes are.
const VisibleNote = "In the code you are shown, characters that a reader wouldn't see are written as escapes: \\r for a carriage return, and \\u{202E}, say, for others, by code point. " +
	"The file usually has the character itself there, so don't report the escape as a mistake in the code. A hidden character that can mislead a reader or change what the code does is worth reporting as such."

// hidden reports whether r is a control or formatting character, or one of the
// few other characters that show as nothing. A tab and a newline aren't.
func hidden(r rune) bool {
	switch {
	case r == '\t' || r == '\n':
		return false
	case r < 0x20 || r == 0x7f:
		return true
	case r < 0x80:
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf) || r == '\u2028' || r == '\u2029' || r == '\u3164' || r == '\uffa0' ||
		r == '\u115f' || r == '\u1160' || (r >= 0xfe00 && r <= 0xfe0e) || (r >= 0xe0100 && r <= 0xe01ef)
}
