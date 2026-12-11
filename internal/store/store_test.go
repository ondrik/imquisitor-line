package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSessionRoundTripAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if sess, err := s.LoadSession(); err != nil || sess != nil {
		t.Fatalf("empty store: got %v, %v", sess, err)
	}
	want := &Session{
		Mid: "u123", AccessToken: "a", RefreshToken: "r", Certificate: "c",
		ExportedKeyMap: map[string]string{"7": "key"}, Revision: 42, RevisionAt: 1000,
	}
	if err := s.SaveSession(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadSession()
	if err != nil {
		t.Fatal(err)
	}
	if got.Mid != want.Mid || got.AccessToken != "a" || got.RefreshToken != "r" || got.Certificate != "c" ||
		got.ExportedKeyMap["7"] != "key" || got.Revision != 42 || got.RevisionAt != 1000 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if !got.LoggedIn() {
		t.Fatal("session with token should be logged in")
	}

	assertMode(t, dir, 0o700)
	assertMode(t, filepath.Join(dir, sessionFile), 0o600)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}

	if err := s.DeleteSession(); err != nil {
		t.Fatal(err)
	}
	if sess, _ := s.LoadSession(); sess != nil {
		t.Fatal("session should be gone")
	}
	if err := s.DeleteSession(); err != nil {
		t.Fatal("deleting twice should not fail:", err)
	}
}

func TestSecretIsStable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertMode(t, dir, 0o700)
	a, err := s.Secret()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 64 {
		t.Fatalf("secret length %d", len(a))
	}
	b, err := s.Secret()
	if err != nil || a != b {
		t.Fatalf("secret changed: %q vs %q (%v)", a, b, err)
	}
	assertMode(t, filepath.Join(dir, secretFile), 0o600)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s: mode %o, want %o", path, got, want)
	}
}
