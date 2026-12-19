package config

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/yyx462/sql-buddy/go/internal/pystr"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// This file reads INI text the way configparser.RawConfigParser() does — the
// parser connections/config_util.read_config builds — so a db.ini means the
// same thing to both tools. The rules ported here, and pinned by the tests
// against CPython's own answers:
//
//   - a full-line comment starts with `#` or `;`; there are NO inline
//     comments (RawConfigParser disables them), so `host = h   # note`
//     reads the comment into the value;
//   - a section header is `[name]` — from the first `[` to the LAST `]` of
//     the line; anything after it is ignored;
//   - an option is `key = value` or `key: value`: the FIRST `=` or `:`
//     splits it; the key is lower-cased; the value is stripped;
//   - a line indented deeper than the option line above it continues that
//     option's value, blank lines inside included; a comment line inside is
//     dropped;
//   - a duplicate section or key is an error (strict=True), and so is a
//     key with no delimiter, a value with no key, or content before the
//     first section header.

// defaultSection is configparser's DEFAULTSECT: keys declared there apply
// to every section, and it is never listed among the sections.
const defaultSection = "DEFAULT"

// sectionData is one section's own keys in file order.
type sectionData struct {
	order  []string
	values map[string]string
}

func (d *sectionData) get(key string) (string, bool) {
	v, ok := d.values[key]
	return v, ok
}

// keysWithDefaults lists the section's own keys, then the keys it inherits
// from defaults that it does not override — the order of cfg[section].items().
func (d *sectionData) keysWithDefaults(defaults *sectionData) []string {
	out := make([]string, 0, len(d.order)+len(defaults.order))
	out = append(out, d.order...)
	for _, k := range defaults.order {
		if _, own := d.values[k]; !own {
			out = append(out, k)
		}
	}
	return out
}

// parseError is configparser's ParsingError: the lines that are not
// `key = value`, each with its number. The line text itself is withheld —
// on a malformed password line it would otherwise travel back to the agent
// inside the error JSON.
type parseError struct {
	lines []int
	kinds []string
}

func (e *parseError) Error() string {
	var b strings.Builder
	b.WriteString("Source contains parsing errors: '<string>'")
	for i, n := range e.lines {
		fmt.Fprintf(&b, "\n\t[line %2d]: %s", n, e.kinds[i])
	}
	return b.String()
}

const (
	notKeyValue = "not a `key = value` line (content withheld: it may hold a credential)"
	noKey       = "no key before the `=` or `:` (content withheld: it may hold a credential)"
)

// parseINI turns decoded db.ini text into ordered sections plus the
// defaults. On a duplicate it returns the error at once, as the strict
// parser does; other bad lines are collected and reported at the end.
func parseINI(src string) (order []string, sections map[string]*sectionData, defaults *sectionData, err error) {
	sections = map[string]*sectionData{}
	defaults = &sectionData{values: map[string]string{}}
	var (
		cursect      *sectionData
		sectname     string
		optname      string
		indentLevel  int
		seenSections = map[string]bool{}
		seenOptions  = map[[2]string]bool{}
		lines        = map[string][]string{} // the value lines of the option being built, per section+key
		bad          parseError
	)
	appendTo := func(key, line string) {
		lines[sectname+"\x00"+key] = append(lines[sectname+"\x00"+key], line)
	}

	for i, line := range strings.Split(src, "\n") {
		lineno := i + 1
		stripped := pystr.Strip(line)
		isComment := strings.HasPrefix(stripped, "#") || strings.HasPrefix(stripped, ";")
		clean := stripped
		if isComment {
			clean = ""
		}
		if clean == "" {
			// A blank line belongs to the value above it; a comment line
			// does not, and neither starts anything new.
			if !isComment && cursect != nil && optname != "" {
				appendTo(optname, "")
			}
			continue
		}
		curIndent := indentOf(line)
		if cursect != nil && optname != "" && curIndent > indentLevel {
			appendTo(optname, clean) // continuation of the value above
			continue
		}
		indentLevel = curIndent

		if header, ok := sectionHeader(clean); ok {
			sectname = header
			if existing, ok := sections[sectname]; ok {
				if seenSections[sectname] {
					return nil, nil, nil, fmt.Errorf("While reading from '<string>' [line %2d]: section %s already exists", lineno, pystr.Repr(sectname))
				}
				cursect = existing
			} else if sectname == defaultSection {
				cursect = defaults
			} else {
				cursect = &sectionData{values: map[string]string{}}
				sections[sectname] = cursect
				order = append(order, sectname)
			}
			seenSections[sectname] = true
			optname = "" // a section never starts with a continuation line
			continue
		}
		if cursect == nil {
			return nil, nil, nil, fmt.Errorf("File contains no section headers.\nfile: '<string>', line: %d\n(content withheld: it may hold a credential)", lineno)
		}

		key, value, ok := optionLine(clean)
		if !ok {
			bad.lines = append(bad.lines, lineno)
			bad.kinds = append(bad.kinds, notKeyValue)
			continue
		}
		key = strings.ToLower(key) // optionxform: option names are case-insensitive
		if key == "" {
			bad.lines = append(bad.lines, lineno)
			bad.kinds = append(bad.kinds, noKey)
		}
		pair := [2]string{sectname, key}
		if seenOptions[pair] {
			return nil, nil, nil, fmt.Errorf("While reading from '<string>' [line %2d]: option %s in section %s already exists", lineno, pystr.Repr(key), pystr.Repr(sectname))
		}
		seenOptions[pair] = true
		cursect.order = append(cursect.order, key)
		lines[sectname+"\x00"+key] = []string{value}
		optname = key
	}

	// Multi-line values join with newlines; trailing whitespace is trimmed.
	finish := func(name string, d *sectionData) {
		for _, k := range d.order {
			d.values[k] = pystr.TrimRight(strings.Join(lines[name+"\x00"+k], "\n"))
		}
	}
	finish(defaultSection, defaults)
	for name, d := range sections {
		finish(name, d)
	}
	if len(bad.lines) > 0 {
		return nil, nil, nil, &bad
	}
	return order, sections, defaults, nil
}

// sectionHeader reports the name in a `[name]` header. The regex is
// `\[(?P<header>.+)\]` matched against the start of the stripped line with a
// greedy body: the name runs to the LAST `]`, needs at least one character,
// and whatever follows is ignored.
func sectionHeader(clean string) (string, bool) {
	if clean[0] != '[' {
		return "", false
	}
	end := strings.LastIndexByte(clean, ']')
	if end < 2 {
		return "", false
	}
	return clean[1:end], true
}

// optionLine splits `key = value` / `key: value` at the FIRST delimiter.
func optionLine(clean string) (key, value string, ok bool) {
	i := strings.IndexAny(clean, "=:")
	if i < 0 {
		return "", "", false
	}
	return pystr.TrimRight(clean[:i]), pystr.Strip(clean[i+1:]), true
}

// indentOf is the column of the first non-space character, in code points.
func indentOf(line string) int {
	n := 0
	for _, r := range line {
		if !pystr.IsSpace(r) {
			break
		}
		n++
	}
	return n
}

// decodeINI is read_config's encoding ladder for the raw bytes: utf-8-sig,
// utf-8, gbk (then mbcs on Windows), and as a last resort utf-8 with the
// undecodable bytes replaced. The first two are the same test — a file is
// valid UTF-8 or it is not — and a leading byte-order mark is dropped.
func decodeINI(raw []byte) string {
	if utf8.Valid(raw) {
		return strings.TrimPrefix(string(raw), "\uFEFF")
	}
	if s, ok := decodeGBK(raw); ok {
		return s
	}
	return replaceInvalidUTF8(raw)
}

// replaceInvalidUTF8 is bytes.decode("utf-8", errors="replace"): one U+FFFD
// per maximal invalid subpart — an invalid start byte on its own, or the
// well-formed prefix of a multi-byte sequence that is cut short. (Converting
// the bytes to a string would keep them; Go substitutes U+FFFD only when the
// string is ranged over, and then one per byte.)
func replaceInvalidUTF8(raw []byte) string {
	var b strings.Builder
	b.Grow(len(raw) + 8)
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(string(raw[i:]))
		if r != utf8.RuneError || size != 1 {
			b.Write(raw[i : i+size])
			i += size
			continue
		}
		b.WriteRune(utf8.RuneError)
		i += invalidSubpart(raw[i:])
	}
	return b.String()
}

// invalidSubpart returns how many bytes the invalid subpart starting at
// s[0] covers: 1 for an invalid start byte, else the lead byte plus the
// following bytes that could continue it, up to the sequence's length.
func invalidSubpart(s []byte) int {
	var n int
	var lo, hi byte // the range the second byte must fall in
	switch lead := s[0]; {
	case lead >= 0xC2 && lead <= 0xDF:
		n, lo, hi = 2, 0x80, 0xBF
	case lead == 0xE0:
		n, lo, hi = 3, 0xA0, 0xBF
	case lead >= 0xE1 && lead <= 0xEC, lead >= 0xEE && lead <= 0xEF:
		n, lo, hi = 3, 0x80, 0xBF
	case lead == 0xED:
		n, lo, hi = 3, 0x80, 0x9F // no surrogates
	case lead == 0xF0:
		n, lo, hi = 4, 0x90, 0xBF
	case lead >= 0xF1 && lead <= 0xF3:
		n, lo, hi = 4, 0x80, 0xBF
	case lead == 0xF4:
		n, lo, hi = 4, 0x80, 0x8F // above U+10FFFF is invalid
	default:
		return 1 // a stray continuation byte, or an out-of-range lead
	}
	if len(s) < 2 || s[1] < lo || s[1] > hi {
		return 1
	}
	k := 2
	for k < n && k < len(s) && s[k] >= 0x80 && s[k] <= 0xBF {
		k++
	}
	return k
}

// decodeGBK decodes GBK, the encoding of db.ini files written on Chinese
// Windows. Python's gbk codec raises on a bad byte and the ladder moves on;
// Go's decoder substitutes U+FFFD instead, so a replacement character is
// that failure.
func decodeGBK(raw []byte) (string, bool) {
	out, err := simplifiedchinese.GBK.NewDecoder().Bytes(raw)
	if err != nil || strings.ContainsRune(string(out), utf8.RuneError) {
		return "", false
	}
	return string(out), true
}
