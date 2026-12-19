// Package homepath resolves a leading `~` in a path.
//
// It is the one helper connections/config_util.py (via os.path.expanduser on
// $SQL_BUDDY_CONFIG) and db_security.py (on $SQL_BUDDY_ENV_FILE) share, kept
// in a leaf package so neither reader imports the other.
package homepath

import (
	"os"
	"path/filepath"
	"strings"
)

// ExpandUser resolves a leading `~` to the current user's home directory —
// `~` alone, and `~/rest` or `~\rest` — the way os.path.expanduser does; the
// rest of the path is joined verbatim, not cleaned. Anything else comes back
// unchanged. `~otheruser` is not resolved (no passwd lookup in a Go binary).
func ExpandUser(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"), strings.HasPrefix(p, `~\`):
		return home + string(filepath.Separator) + p[2:]
	}
	return p
}
