package pystr

import (
	"strings"
	"testing"
)

// TestReprMatchesPythonRepr: every want is repr(in) as printed by CPython 3.13.
func TestReprMatchesPythonRepr(t *testing.T) {
	for in, want := range map[string]string{
		"ck-nope":     `'ck-nope'`,
		"it's":        `"it's"`,     // a single quote moves the quoting to double quotes
		`say "hi"`:    `'say "hi"'`, // … only when there is no double quote
		`a'b"c`:       `'a\'b"c'`,   // both present: single quotes, the single one escaped
		"tab\there":   `'tab\there'`,
		"line\nbreak": `'line\nbreak'`,
		"back\\slash": `'back\\slash'`,
		"\x01":        `'\x01'`,
		"\x7f":        `'\x7f'`,
		"\u00a0":      `'\xa0'`,       // a space that is not ASCII space is escaped
		"\u2028":      `'\u2028'`,     // line separator
		"\u200b":      `'\u200b'`,     // zero width space (format)
		"\U0001F600":  "'\U0001F600'", // emoji is printable and stays raw
		"\u0301":      "'\u0301'",     // a combining mark is printable and stays raw
		"中文":          `'中文'`,         // printable non-ASCII stays
		"":            `''`,
	} {
		if got := Repr(in); got != want {
			t.Errorf("Repr(%q) = %s, Python says %s", in, got, want)
		}
	}
}

func TestSpaceFollowsStrIsspace(t *testing.T) {
	// U+001C to U+001F are separators to Python and not to Go.
	if got, want := Strip("\x1c\x1d a\x1e b \x1f"), "a\x1e b"; got != want {
		t.Errorf("Strip = %q, want %q", got, want)
	}
	if got, want := Strip(" \t\u00a0\u3000x\u2003\n"), "x"; got != want {
		t.Errorf("Strip = %q, want %q", got, want)
	}
	// U+200B (zero width space) is not whitespace to either.
	if got, want := Strip("\u200bx\u200b"), "\u200bx\u200b"; got != want {
		t.Errorf("Strip = %q, want %q", got, want)
	}
	if got, want := TrimRight("v \n\t\u0085"), "v"; got != want {
		t.Errorf("TrimRight = %q, want %q", got, want)
	}
}

func TestPrefixCutsCodeAtPoints(t *testing.T) {
	s := strings.Repeat("表", 150)
	if got, want := Prefix(s, 100), strings.Repeat("表", 100); got != want {
		t.Errorf("Prefix(150 CJK, 100) has %d runes, want %d", len([]rune(got)), len([]rune(want)))
	}
	for _, n := range []int{0, 1, 149, 150, 151, 1000} {
		if got := Prefix(s, n); n <= 150 && len([]rune(got)) != n || n > 150 && got != s {
			t.Errorf("Prefix(s, %d) = %d runes", n, len([]rune(got)))
		}
	}
	if got, want := Prefix("ab表cd", 3), "ab表"; got != want {
		t.Errorf("Prefix = %q, want %q", got, want)
	}
}

func TestUpperFoldsLikeStrUpper(t *testing.T) {
	for in, want := range map[string]string{
		"insert":        "INSERT",
		"ınsert":        "INSERT", // dotless i: a simple mapping Go knows
		"ſelect":        "SELECT", // long s: likewise
		"ｉnsert":        "ＩNSERT", // full width stays full width, in both
		"ß":             "SS",
		"straße":        "STRASSE",
		"ﬀ ﬁ ﬂ ﬃ ﬄ ﬅ ﬆ": "FF FI FL FFI FFL ST ST",
		"":              "",
	} {
		if got := Upper(in); got != want {
			t.Errorf("Upper(%q) = %q, Python says %q", in, got, want)
		}
	}
}
