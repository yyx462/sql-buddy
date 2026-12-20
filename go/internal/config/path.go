package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yyx462/sql-buddy/go/internal/homepath"
	"github.com/yyx462/sql-buddy/go/internal/pystr"
)

// Path is the db.ini to read (connections.config_util.config_path()).
//
// $SQL_BUDDY_CONFIG wins: it may name the file itself or a directory holding
// it, with `~` expanded. Otherwise it is the per-user db.ini (DefaultDir).
//
// Python has a third candidate — the checkout-relative
// connections/config/db.ini — located from its own source file. A compiled
// binary has no source file to locate it from, so the Go tool does not look
// there; a checkout run points both tools at one file with
// $SQL_BUDDY_CONFIG (ADR 0006). Python falls back to its write path when no
// candidate exists, which for an installed copy is the same per-user file.
func Path() string {
	if raw := os.Getenv(EnvOverride); raw != "" {
		p := homepath.ExpandUser(raw)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return filepath.Join(p, FileName)
		}
		return p
	}
	return filepath.Join(DefaultDir(), FileName)
}

// DefaultDir is the per-user config dir, resolved like the Python tool's
// platformdirs.user_config_dir("sql-buddy") on each OS, so both tools read
// the same file:
//
//	linux   $XDG_CONFIG_HOME/sql-buddy when that is set and non-blank,
//	        else ~/.config/sql-buddy
//	macOS   ~/Library/Application Support/sql-buddy   (XDG is ignored)
//	windows %LOCALAPPDATA%\sql-buddy\sql-buddy        (platformdirs doubles
//	        the app name when no author is given)
//
// `~` is expanded by homepath.ExpandUser, the same os.path.expanduser
// platformdirs calls. On Windows platformdirs asks the Win32 API for the
// Local AppData folder, which is %LOCALAPPDATA% for a standard profile; Go
// reads the variable and falls back to <profile>\AppData\Local.
func DefaultDir() string {
	switch runtime.GOOS {
	case "windows":
		root := os.Getenv("LOCALAPPDATA")
		if root == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "."
			}
			root = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(root, appName, appName)
	case "darwin":
		return joinHome("~/Library/Application Support")
	default:
		// platformdirs strips $XDG_CONFIG_HOME and ignores it when blank.
		if xdg := pystr.Strip(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			if strings.HasSuffix(xdg, "/") {
				return xdg + appName
			}
			return xdg + "/" + appName
		}
		return joinHome("~/.config")
	}
}

// joinHome expands a `~` path and appends the app name, the way platformdirs
// does (os.path.expanduser, then os.path.join). "." when no home is known.
func joinHome(tildePath string) string {
	home := homepath.ExpandUser(tildePath)
	if strings.HasPrefix(home, "~") {
		return "."
	}
	return filepath.Join(home, appName)
}

// appName is the dir name under the per-user config root.
const appName = "sql-buddy"
