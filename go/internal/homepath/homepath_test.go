package homepath

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestExpandUserMatchesOSPathExpanduser(t *testing.T) {
	t.Setenv("HOME", filepath.Join("/users", "tester"))
	t.Setenv("USERPROFILE", filepath.Join("C:", "Users", "tester"))
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	for in, want := range map[string]string{
		"~":                         home,
		"~/cfg/db.ini":              home + sep + filepath.FromSlash("cfg/db.ini"),
		`~\cfg\db.ini`:              home + sep + filepath.FromSlash(`cfg\db.ini`),
		"~/a/../b":                  home + sep + filepath.FromSlash("a/../b"), // joined verbatim, not cleaned
		"~otheruser/cfg/db.ini":     "~otheruser/cfg/db.ini",                   // another user: left alone
		"/etc/sql-buddy/db.ini":     "/etc/sql-buddy/db.ini",
		"connections/config/db.ini": "connections/config/db.ini",
		"~/x/~/y":                   home + sep + filepath.FromSlash("x/~/y"), // only a leading `~`
		"a~b":                       "a~b",
	} {
		if got := ExpandUser(in); got != want {
			t.Errorf("ExpandUser(%q) = %q, want %q", in, got, want)
		}
	}
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", "")
	} else {
		t.Setenv("HOME", "")
	}
	if got := ExpandUser("~/cfg"); got != "~/cfg" {
		t.Errorf("without a home dir, ExpandUser(\"~/cfg\") = %q, want it unchanged", got)
	}
}
