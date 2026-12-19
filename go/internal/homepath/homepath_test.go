package homepath

import (
	"os"
	"runtime"
	"testing"
)

// check asserts every case against ExpandUser.
func check(t *testing.T, cases map[string]string) {
	t.Helper()
	for in, want := range cases {
		if got := ExpandUser(in); got != want {
			t.Errorf("ExpandUser(%q) = %q, Python says %q", in, got, want)
		}
	}
}

// TestExpandUserMatchesPythonReplaysCPython: every want is
// os.path.expanduser's own output, recorded from CPython 3.13 — posixpath
// with HOME=/users/tester, ntpath with USERPROFILE=C:\Users\tester and
// USERNAME=tester — so the two tools resolve the same file from the same
// $SQL_BUDDY_CONFIG.
func TestExpandUserMatchesPythonReplaysCPython(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Setenv("HOME", "/users/tester")
		check(t, map[string]string{
			"~":                         "/users/tester",
			"~/cfg/db.ini":              "/users/tester/cfg/db.ini",
			"~/a/../b":                  "/users/tester/a/../b", // joined verbatim, not cleaned
			"~/x/~/y":                   "/users/tester/x/~/y",  // only a leading `~`
			"~\\cfg\\db.ini":            "~\\cfg\\db.ini",       // `\` is not a separator here
			"~tester/sub/x":             "~tester/sub/x",        // `~user`: a passwd lookup, left alone
			"~otheruser/cfg/db.ini":     "~otheruser/cfg/db.ini",
			"/etc/sql-buddy/db.ini":     "/etc/sql-buddy/db.ini",
			"connections/config/db.ini": "connections/config/db.ini",
			"a~b":                       "a~b",
			"":                          "",
		})
		return
	}

	t.Setenv("USERPROFILE", `C:\Users\tester`)
	t.Setenv("USERNAME", "tester")
	check(t, map[string]string{
		"~":                         `C:\Users\tester`,
		"~/cfg/db.ini":              `C:\Users\tester/cfg/db.ini`, // the path's own separator is kept
		`~\cfg\db.ini`:              `C:\Users\tester\cfg\db.ini`,
		"~/a/../b":                  `C:\Users\tester/a/../b`,        // joined verbatim, not cleaned
		"~/x/~/y":                   `C:\Users\tester/x/~/y`,         // only a leading `~`
		"~tester/sub/x":             `C:\Users\tester/sub/x`,         // `~` plus the current user's name
		"~otheruser/cfg/db.ini":     `C:\Users\otheruser/cfg/db.ini`, // a sibling of a profile dir named after the user
		"/etc/sql-buddy/db.ini":     "/etc/sql-buddy/db.ini",
		"connections/config/db.ini": "connections/config/db.ini",
		"a~b":                       "a~b",
		"":                          "",
	})

	// A profile dir not named after the user: another user's home cannot be
	// guessed and the path is left alone.
	t.Setenv("USERPROFILE", `C:\Profiles\custom`)
	check(t, map[string]string{
		"~":              `C:\Profiles\custom`,
		"~/cfg":          `C:\Profiles\custom/cfg`,
		"~tester/sub":    `C:\Profiles\custom/sub`,
		"~otheruser/sub": `~otheruser/sub`,
	})

	// Without USERPROFILE the home is HOMEDRIVE + HOMEPATH.
	os.Unsetenv("USERPROFILE")
	t.Setenv("HOMEDRIVE", `D:`)
	t.Setenv("HOMEPATH", `\Users\tester`)
	check(t, map[string]string{"~": `D:\Users\tester`, "~/cfg": `D:\Users\tester/cfg`})
}

// TestExpandUserWindowsMatchesNtpathEverywhere exercises the Windows
// expansion on every OS: these cases depend only on %USERPROFILE%, not on
// Windows path separators, so a regression shows up before CI does. The
// wants are ntpath.expanduser's output with USERPROFILE=C:\Users\tester.
func TestExpandUserWindowsMatchesNtpathEverywhere(t *testing.T) {
	t.Setenv("USERPROFILE", `C:\Users\tester`)
	t.Setenv("USERNAME", "tester")
	for in, want := range map[string]string{
		"~":            `C:\Users\tester`,
		"~/cfg/db.ini": `C:\Users\tester/cfg/db.ini`,
		`~\cfg\db.ini`: `C:\Users\tester\cfg\db.ini`,
		"~/a/../b":     `C:\Users\tester/a/../b`,
		"~/x/~/y":      `C:\Users\tester/x/~/y`,
		"~tester/sub":  `C:\Users\tester/sub`,
		"/no/tilde":    "/no/tilde",
	} {
		if got := expandUserWindows(in); got != want {
			t.Errorf("expandUserWindows(%q) = %q, ntpath says %q", in, got, want)
		}
	}
}

// TestExpandUserWithoutAHomeLeavesThePathAlone: when no home can be found
// the path comes back unchanged — Python's "if user or $HOME is unknown, do
// nothing".
func TestExpandUserWithoutAHomeLeavesThePathAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		os.Unsetenv("USERPROFILE")
		os.Unsetenv("HOMEPATH")
	} else {
		os.Unsetenv("HOME")
	}
	for _, in := range []string{"~/cfg", "~", "~user/x"} {
		if got := ExpandUser(in); got != in {
			t.Errorf("without a home, ExpandUser(%q) = %q, want it unchanged", in, got)
		}
	}
	if got := ExpandUser("/no/tilde"); got != "/no/tilde" {
		t.Errorf("ExpandUser(\"/no/tilde\") = %q", got)
	}
}
