// Package pystr provides the handful of Python str semantics the port relies
// on wherever a Go result must equal what the Python tool would have produced:
// a db.ini value, an error message that reaches an agent, or a Query excerpt.
//
// Go's strings package differs from Python in small, sharp ways — where a
// byte index can split a multi-byte character, which characters count as
// whitespace, and which characters uppercase to more than one letter — and
// each function here exists because of one of those differences.
package pystr

import (
	"strconv"
	"strings"
	"unicode"
)

// IsSpace reports whether r is whitespace by str.isspace(): the Unicode
// whitespace Go knows, plus the four ASCII separators U+001C to U+001F.
func IsSpace(r rune) bool {
	return unicode.IsSpace(r) || ('\x1c' <= r && r <= '\x1f')
}

// Strip is str.strip(): whitespace removed from both ends.
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// TrimRight is str.rstrip(): trailing whitespace removed.
func TrimRight(s string) string { return strings.TrimRightFunc(s, IsSpace) }

// Prefix is s[:n] by code point. A byte slice would cut a multi-byte
// character in half and leave an invalid string.
func Prefix(s string, n int) string {
	for i := range s { // byte index of each rune's start
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// fullUpper holds the characters whose str.upper() is more than one code
// point AND spells ASCII letters. strings.ToUpper applies only the one-rune
// simple mappings and leaves these alone (ß, the Latin ligatures). The
// Greek and Armenian full mappings never spell a keyword and are omitted.
var fullUpper = map[rune]string{
	'ß': "SS",
	'ﬀ': "FF", 'ﬁ': "FI", 'ﬂ': "FL", 'ﬃ': "FFI", 'ﬄ': "FFL", 'ﬅ': "ST", 'ﬆ': "ST",
}

// Upper is str.upper() for text that is compared against ASCII keywords:
// simple case mapping plus the multi-letter entries in fullUpper.
func Upper(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { _, ok := fullUpper[r]; return ok }) {
		return strings.ToUpper(s)
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		if rep, ok := fullUpper[r]; ok {
			b.WriteString(rep)
			continue
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	return b.String()
}

// Repr is repr() for a str: the form Python's error messages quote names in.
// Single quotes unless the text holds a single quote and no double quote;
// backslash, the quote character and line breaks are escaped; other
// non-printable characters appear as \xNN or \uNNNN; printable non-ASCII
// stays as is.
func Repr(s string) string {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\' || r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case !unicode.IsPrint(r):
			if r <= 0xFF {
				b.WriteString(`\x`)
				b.WriteString(padHex(r, 2))
			} else {
				b.WriteString(`\u`)
				b.WriteString(padHex(r, 4))
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

func padHex(r rune, width int) string {
	h := strconv.FormatInt(int64(r), 16)
	for len(h) < width {
		h = "0" + h
	}
	return h
}
