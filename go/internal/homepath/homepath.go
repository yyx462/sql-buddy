// Package homepath resolves a leading `~` in a path.
//
// It is the one helper connections/config_util.py (os.path.expanduser on
// $SQL_BUDDY_CONFIG), db_security.py (on $SQL_BUDDY_ENV_FILE) and
// platformdirs (on the per-user dirs) share, kept in a leaf package so none
// of them imports another. The result reaches agents inside error messages,
// so it is os.path.expanduser rule for rule: posixpath's on unix, ntpath's on
// Windows.
package homepath

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ExpandUser expands a leading `~` to the user's home directory and returns
// the rest of the path joined verbatim, as os.path.expanduser does — the
// path's own separators are kept and nothing is cleaned.
//
//   - unix: `$HOME` (else the passwd database in Python; here the path is
//     left alone); only `/` separates `~` from the rest, and `~otheruser`
//     is left alone (Python looks it up in the passwd database).
//   - Windows: `%USERPROFILE%`, else `%HOMEDRIVE%%HOMEPATH%`; `/` and `\`
//     both separate. `~name` for another user resolves only when the
//     profile dir is named after the current user and `name` is a sibling
//     of it (ntpath's guess); otherwise it is left alone.
//
// A path that does not start with `~` comes back unchanged.
func ExpandUser(p string) string {
	if !strings.HasPrefix(p, "~") {
		return p
	}
	if runtime.GOOS == "windows" {
		return expandUserWindows(p)
	}
	i := strings.Index(p[1:], "/")
	if i < 0 {
		i = len(p) - 1
	}
	i++ // index of the first `/` at or after 1, else len(p)
	if i != 1 {
		return p // `~user`: needs the passwd database
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	home = strings.TrimRight(home, "/")
	if home+p[i:] == "" {
		return "/"
	}
	return home + p[i:]
}

func expandUserWindows(p string) string {
	i := 1
	for i < len(p) && p[i] != '\\' && p[i] != '/' {
		i++
	}
	home, ok := os.LookupEnv("USERPROFILE")
	if !ok {
		homepath, ok := os.LookupEnv("HOMEPATH")
		if !ok {
			return p
		}
		home = os.Getenv("HOMEDRIVE") + homepath
	}
	if i != 1 { // `~name`
		target, current := p[1:i], os.Getenv("USERNAME")
		if target != current {
			if current != filepath.Base(home) {
				return p // another user's profile cannot be located
			}
			home = filepath.Join(filepath.Dir(home), target)
		}
	}
	return home + p[i:]
}
