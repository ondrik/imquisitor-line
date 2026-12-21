package suggestdump

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dump")
	var calls []string
	call := func(_ context.Context, method string, args []any) (int, []byte, error) {
		calls = append(calls, method)
		if method == "getSuggestDictionarySetting" && len(calls) == 1 {
			return 200, []byte(`{"code":0,"data":{"settings":[{"language":"en","resource":{"dataUrl":"https:\/\/dl.stickershop.line.naver.jp\/suggest\/en.zip","version":3}},{"x":"https://evil.example.com/a"}]}}`), nil
		}
		return 400, []byte(`{"code":10051,"message":"RESPONSE_ERROR"}`), nil
	}
	var fetched []string
	fetch := func(_ context.Context, u string) ([]byte, string, error) {
		fetched = append(fetched, u)
		return []byte("PK\x03\x04rest"), "application/zip", nil
	}
	var out bytes.Buffer
	if err := Run(context.Background(), call, fetch, []string{"789", "6362"}, dir, &out); err != nil {
		t.Fatal(err)
	}
	if len(calls) != len(attempts(nil)) {
		t.Errorf("calls: %v", calls)
	}
	if len(fetched) != 1 || fetched[0] != "https://dl.stickershop.line.naver.jp/suggest/en.zip" {
		t.Errorf("downloads: %v (only LINE hosts, unescaped)", fetched)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "download-01.bin")); err != nil || !bytes.HasPrefix(b, []byte("PK")) {
		t.Errorf("download not saved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "01-getSuggestDictionarySetting-request-revision.json")); err != nil {
		t.Errorf("answer not saved: %v", err)
	}
	s := out.String()
	for _, want := range []string{"looks like zip", "skipped (not a LINE server): https://evil.example.com/a", "HTTP 400"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
}

func TestAllowedHost(t *testing.T) {
	for u, want := range map[string]bool{
		"https://stickershop.line-scdn.net/x":    true,
		"https://dl.stickershop.line.naver.jp/x": true,
		"http://stickershop.line-scdn.net/x":     false,
		"https://line-scdn.net.evil.com/x":       false,
		"https://example.com/x":                  false,
	} {
		if allowedHost(u) != want {
			t.Errorf("allowedHost(%q) != %v", u, want)
		}
	}
}

func TestKind(t *testing.T) {
	for in, want := range map[string]string{"\x1f\x8b..": "gzip", "PK\x03\x04": "zip", "SQLite format 3\x00": "sqlite", ` {"a":1}`: "json?", "zz": "unknown"} {
		if got := Kind([]byte(in)); got != want {
			t.Errorf("Kind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAttemptsLimitProductIDs(t *testing.T) {
	ids := make([]string, 50)
	for i := range ids {
		ids[i] = "1"
	}
	for _, a := range attempts(ids) {
		if a.method != "getSuggestResourcesV2" || a.variant == "positional" {
			continue
		}
		if n := len(a.args[0].(map[string]any)["productIds"].([]string)); n != maxProductIDs {
			t.Errorf("%s: %d product IDs", a.variant, n)
		}
	}
}
