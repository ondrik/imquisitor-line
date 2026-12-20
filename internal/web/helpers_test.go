package web

import (
	"os"
	"testing"
)

// knownBug skips a regression test for a bug that is still open, unless
// IMQL_KNOWN_BUGS=1. When the bug is fixed, delete the knownBug line and the
// test becomes a normal regression test.
func knownBug(t testing.TB, issue int) {
	t.Helper()
	if os.Getenv("IMQL_KNOWN_BUGS") != "1" {
		t.Skipf("known bug #%d: https://github.com/ondrik/imquisitor-line/issues/%d (set IMQL_KNOWN_BUGS=1 to run)", issue, issue)
	}
}
