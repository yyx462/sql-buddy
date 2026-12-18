package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// EnvOverride names the db.ini (or the directory holding it) explicitly.
// When set it is strict: a missing file is an error, never a fallback.
const EnvOverride = "SQL_BUDDY_CONFIG"

// appName is the dir name under the per-user config root.
const appName = "sql-buddy"

// Path is the db.ini to read: $SQL_BUDDY_CONFIG when set, else the per-user
// config dir's db.ini.
func Path() string {
	if raw := os.Getenv(EnvOverride); raw != "" {
		p := expandUser(raw)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return filepath.Join(p, FileName)
		}
		return p
	}
	return filepath.Join(DefaultDir(), FileName)
}

// DefaultDir is the per-user config dir, the same one the Python tool's
// platformdirs.user_config_dir("sql-buddy") resolves to on each OS:
// ~/.config/sql-buddy on Linux, ~/Library/Application Support/sql-buddy on
// macOS, %LOCALAPPDATA%\sql-buddy\sql-buddy on Windows (platformdirs doubles
// the app name when no author is given).
func DefaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	switch runtime.GOOS {
	case "windows":
		root := os.Getenv("LOCALAPPDATA")
		if root == "" {
			root = filepath.Join(home, "AppData", "Local")
		}
		return filepath.Join(root, appName, appName)
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", appName)
	default:
		return filepath.Join(home, ".config", appName)
	}
}

// expandUser resolves a leading `~` the way os.path.expanduser does for the
// current user.
func expandUser(p string) string {
	if p == "~" {
		home, _ := os.UserHomeDir()
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
