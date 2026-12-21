// Package suggestdump implements `imquisitor-line debug suggest-dictionary`:
// it asks LINE for its sticker suggestion dictionaries (the keyword lists the
// LINE apps use to suggest stickers while typing) and saves what it gets, so
// the file format can be studied. Nothing here is used by the running helper.
//
// The calls are ShopService.getSuggestDictionarySetting and
// getSuggestResourcesV2, as named in LINE's Thrift definitions published by
// open-source LINE clients (CHRLINE, linejs). The argument shapes the web
// gateway expects aren't documented, so a few are tried; every answer is
// saved as it came.
package suggestdump

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Caller makes one ShopService RPC with positional JSON args and returns the
// HTTP status and body (also for non-200 answers).
type Caller func(ctx context.Context, method string, args []any) (status int, body []byte, err error)

// Fetcher downloads a URL found in an answer.
type Fetcher func(ctx context.Context, u string) (body []byte, contentType string, err error)

type attempt struct {
	method, variant string
	args            []any
}

// maxProductIDs keeps getSuggestResourcesV2 requests small.
const (
	maxProductIDs = 20
	maxDownloads  = 20
)

// productTypeSticker is ProductType.STICKER in LINE's Thrift definitions.
const productTypeSticker = 1

func attempts(stickerPacks []string) []attempt {
	ids := stickerPacks[:min(len(stickerPacks), maxProductIDs)]
	if ids == nil {
		ids = []string{}
	}
	return []attempt{
		{"getSuggestDictionarySetting", "request-revision", []any{map[string]any{"revision": 0}}},
		{"getSuggestDictionarySetting", "request-empty", []any{map[string]any{}}},
		{"getSuggestDictionarySetting", "no-args", nil},
		{"getSuggestResourcesV2", "request", []any{map[string]any{"productType": productTypeSticker, "productIds": ids}}},
		{"getSuggestResourcesV2", "request-enum-name", []any{map[string]any{"productType": "STICKER", "productIds": ids}}},
		{"getSuggestResourcesV2", "positional", []any{productTypeSticker, ids}},
	}
}

var urlRE = regexp.MustCompile(`https?://[^\s"'<>\\]+`)

// allowedHost limits downloads to LINE's own servers.
func allowedHost(u string) bool {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" {
		return false
	}
	h := strings.ToLower(p.Hostname())
	for _, d := range []string{"line-scdn.net", "line-apps.com", "line.naver.jp", "line.me", "naver.jp"} {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// urlsIn returns the distinct URLs in a JSON answer (with "\/" unescaped).
func urlsIn(body []byte) []string {
	text := strings.ReplaceAll(string(body), `\/`, `/`)
	text = strings.ReplaceAll(text, `&`, `&`)
	var out []string
	seen := map[string]bool{}
	for _, u := range urlRE.FindAllString(text, -1) {
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// Kind guesses a downloaded file's format from its first bytes.
func Kind(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{0x1f, 0x8b}):
		return "gzip"
	case bytes.HasPrefix(b, []byte("PK\x03\x04")):
		return "zip"
	case bytes.HasPrefix(b, []byte("SQLite format 3\x00")):
		return "sqlite"
	case bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return "zstd"
	case bytes.HasPrefix(b, []byte("BZh")):
		return "bzip2"
	case bytes.HasPrefix(b, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		return "xz"
	}
	t := bytes.TrimSpace(b)
	if len(t) > 0 && (t[0] == '{' || t[0] == '[') {
		return "json?"
	}
	if len(t) > 0 && t[0] == '<' {
		return "xml/html?"
	}
	return "unknown"
}

func preview(b []byte, n int) string {
	s := string(b[:min(len(b), n)])
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' {
			return '.'
		}
		return r
	}, s)
	return strings.ReplaceAll(s, "\n", " ")
}

// Run tries the suggestion RPCs, saves every answer and every LINE file the
// answers point to into dir, and prints a summary to out.
func Run(ctx context.Context, call Caller, fetch Fetcher, stickerPacks []string, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saving to %s\n", dir)
	if ids, err := json.Marshal(stickerPacks); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "owned-sticker-packs.json"), ids, 0o600)
	}
	fmt.Fprintf(out, "Owned sticker packs: %d\n\n", len(stickerPacks))

	var found []string
	seen := map[string]bool{}
	for i, a := range attempts(stickerPacks) {
		status, body, err := call(ctx, a.method, a.args)
		name := fmt.Sprintf("%02d-%s-%s.json", i+1, a.method, a.variant)
		if err != nil {
			fmt.Fprintf(out, "%s (%s): request failed: %v\n", a.method, a.variant, err)
			continue
		}
		_ = os.WriteFile(filepath.Join(dir, name), body, 0o600)
		fmt.Fprintf(out, "%s (%s): HTTP %d, %d bytes -> %s\n  %s\n", a.method, a.variant, status, len(body), name, preview(body, 300))
		for _, u := range urlsIn(body) {
			if !seen[u] {
				seen[u] = true
				found = append(found, u)
			}
		}
	}

	fmt.Fprintf(out, "\nURLs in the answers: %d\n", len(found))
	n := 0
	for _, u := range found {
		if !allowedHost(u) {
			fmt.Fprintf(out, "  skipped (not a LINE server): %s\n", u)
			continue
		}
		if n >= maxDownloads {
			fmt.Fprintf(out, "  skipped (limit of %d downloads): %s\n", maxDownloads, u)
			continue
		}
		n++
		body, ctype, err := fetch(ctx, u)
		if err != nil {
			fmt.Fprintf(out, "  %s: download failed: %v\n", u, err)
			continue
		}
		name := fmt.Sprintf("download-%02d.bin", n)
		_ = os.WriteFile(filepath.Join(dir, name), body, 0o600)
		fmt.Fprintf(out, "  %s\n    -> %s: %d bytes, Content-Type %q, looks like %s\n    first bytes: %s\n",
			u, name, len(body), ctype, Kind(body), hex.EncodeToString(body[:min(len(body), 32)]))
	}
	fmt.Fprintf(out, "\nDone. Send the folder %s (or this output) for analysis.\n", dir)
	fmt.Fprintln(out, "It holds LINE's answers and downloaded files; your login token is not in it.")
	return nil
}
