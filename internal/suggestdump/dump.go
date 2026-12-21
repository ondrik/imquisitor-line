// Package suggestdump implements `imquisitor-line debug suggest-dictionary`:
// it asks LINE for its sticker suggestion dictionaries (the keyword lists the
// LINE apps use to suggest stickers while typing) and saves what it gets, so
// the file format can be studied. Nothing here is used by the running helper.
//
// The calls are ShopService.getSuggestDictionarySetting and
// getSuggestResourcesV2, as named in LINE's Thrift definitions published by
// open-source LINE clients (CHRLINE, linejs). LINE's gateway for the Chrome
// extension answers them with 404 REQUEST_NOT_FOUND: it forwards only what
// the extension itself uses, and the extension has no sticker suggestions.
// So they go, as CHRLINE sends them, to LINE's main servers ("legy") in
// Thrift Compact format at /TSHOP4. A getProfile call at /S4 comes first to
// tell whether the server accepts the Chrome extension's login at all.
//
// Per CHRLINE's definitions the answer is, per language, a
// SuggestDictionarySetting {1 language, 2 name, 3 preload,
// 4 suggestResource, 5 patch, 6 suggestTagResource, 7 tagPatch,
// 8 corpusResource}, each resource a SuggestResource {1 dataUrl, 2 version,
// 3 updatedTime}; the files at the dataUrls are downloaded.
package suggestdump

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Caller sends one Thrift Compact request body to path on host and returns
// the HTTP status, the response headers worth keeping and the body (also for
// non-200 answers).
type Caller func(ctx context.Context, host, path string, body []byte) (status int, header map[string]string, resp []byte, err error)

// Fetcher downloads a URL found in an answer.
type Fetcher func(ctx context.Context, u string) (body []byte, contentType string, err error)

// Hosts are LINE's main servers, as CHRLINE names them, tried in order.
var Hosts = []string{"https://legy-jp.line.naver.jp", "https://ga2.line.naver.jp"}

// cdnBase completes a dataUrl that is only a path.
const cdnBase = "https://stickershop.line-scdn.net"

type attempt struct {
	path, method, variant string
	args                  Struct
}

const (
	maxProductIDs = 20
	maxDownloads  = 20
)

// ProductType values in LINE's Thrift definitions.
const (
	productTypeSticker = 1
	productTypeSticon  = 3
)

func profileCheck() attempt {
	return attempt{"/S4", "getProfile", "check-login", Struct{}}
}

func attempts(stickerPacks []string) []attempt {
	ids := StrList(stickerPacks[:min(len(stickerPacks), maxProductIDs)])
	return []attempt{
		{"/TSHOP4", "getSuggestDictionarySetting", "request", Struct{{2, Struct{}}}},
		{"/TSHOP4", "getSuggestDictionarySetting", "no-args", Struct{}},
		{"/TSHOP4", "getSuggestResourcesV2", "sticker", Struct{{2, Struct{{1, I32(productTypeSticker)}, {2, ids}}}}},
		{"/TSHOP4", "getSuggestResourcesV2", "sticon", Struct{{2, Struct{{1, I32(productTypeSticon)}, {2, ids}}}}},
	}
}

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

// urlsIn returns the distinct, sorted URLs among the strings of a decoded
// answer; a path is taken as one on LINE's sticker CDN.
func urlsIn(v any) []string {
	var out []string
	for _, s := range stringsIn(v) {
		switch {
		case strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "http://"):
		case strings.HasPrefix(s, "/") && len(s) > 1 && !strings.ContainsAny(s, " \t\n"):
			s = cdnBase + s
		default:
			continue
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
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

// result is what one request gave.
type result struct {
	Host    string            `json:"host"`
	Path    string            `json:"path"`
	Method  string            `json:"method"`
	Status  int               `json:"status"`
	Header  map[string]string `json:"header,omitempty"`
	Reply   *Reply            `json:"reply,omitempty"`
	Decode  string            `json:"decodeError,omitempty"`
	RawHead string            `json:"rawStart,omitempty"`
}

// succeeded tells whether the answer is a Thrift reply with a return value.
func (r *result) succeeded() bool {
	if r.Reply == nil || r.Reply.Type != "reply" {
		return false
	}
	body, _ := r.Reply.Body.(map[string]any)
	_, ok := body["0"]
	return ok
}

func (r *result) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP %d", r.Status)
	for _, k := range slices.Sorted(maps.Keys(r.Header)) {
		fmt.Fprintf(&b, ", %s: %s", k, r.Header[k])
	}
	return b.String()
}

func send(ctx context.Context, call Caller, host string, a attempt, seq int32) (*result, error) {
	status, hdr, body, err := call(ctx, host, a.path, EncodeCall(a.method, seq, a.args))
	if err != nil {
		return nil, err
	}
	r := &result{Host: host, Path: a.path, Method: a.method, Status: status, Header: hdr}
	if rep, err := DecodeMessage(body); err != nil {
		r.Decode = err.Error()
		r.RawHead = preview(body, 300)
	} else {
		r.Reply = rep
	}
	return r, nil
}

func save(dir, name string, r *result) {
	if b, err := json.MarshalIndent(r, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, name), b, 0o600)
	}
}

// Run checks which of LINE's main servers accepts the login, asks it for the
// suggestion dictionaries, saves every answer and every LINE file the answers
// point to into dir, and prints a summary to out.
func Run(ctx context.Context, call Caller, fetch Fetcher, stickerPacks []string, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saving to %s\n", dir)
	if ids, err := json.Marshal(stickerPacks); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "owned-sticker-packs.json"), ids, 0o600)
	}
	fmt.Fprintf(out, "Owned sticker packs: %d\n\n", len(stickerPacks))

	seq := int32(0)
	host, answered := "", ""
	for _, h := range Hosts {
		seq++
		r, err := send(ctx, call, h, profileCheck(), seq)
		if err != nil {
			fmt.Fprintf(out, "Login check at %s: request failed: %v\n", h, err)
			continue
		}
		if answered == "" {
			answered = h
		}
		if r.succeeded() {
			// The profile itself is personal and not needed: keep only that it came.
			r.Reply.Body = "profile returned (not saved)"
			fmt.Fprintf(out, "Login check at %s: accepted (%s)\n", h, r.describe())
			save(dir, fmt.Sprintf("00-check-%d.json", seq), r)
			host = h
			break
		}
		save(dir, fmt.Sprintf("00-check-%d.json", seq), r)
		fmt.Fprintf(out, "Login check at %s: not accepted (%s)\n  %s\n", h, r.describe(), r.summary())
	}
	if host == "" && answered == "" {
		fmt.Fprintln(out, "\nNo server answered, so the dictionaries can't be asked for this way.")
		fmt.Fprintf(out, "Send this output (or the folder %s) anyway: it shows how LINE refused.\n", dir)
		return nil
	}
	if host == "" {
		host = answered
		fmt.Fprintf(out, "No server accepted the login check; asking %s anyway.\n", host)
	}
	fmt.Fprintln(out)

	var found []string
	for i, a := range attempts(stickerPacks) {
		seq++
		r, err := send(ctx, call, host, a, seq)
		if err != nil {
			fmt.Fprintf(out, "%s (%s): request failed: %v\n", a.method, a.variant, err)
			continue
		}
		name := fmt.Sprintf("%02d-%s-%s.json", i+1, a.method, a.variant)
		save(dir, name, r)
		fmt.Fprintf(out, "%s (%s): %s -> %s\n  %s\n", a.method, a.variant, r.describe(), name, r.summary())
		if r.Reply != nil {
			for _, u := range urlsIn(r.Reply.Body) {
				if !slices.Contains(found, u) {
					found = append(found, u)
				}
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
	fmt.Fprintln(out, "It holds LINE's answers and downloaded files; your login token and profile are not in it.")
	return nil
}

// summary is a one-line preview of the answer.
func (r *result) summary() string {
	if r.Reply == nil {
		return "not Thrift (" + r.Decode + "): " + r.RawHead
	}
	b, _ := json.Marshal(r.Reply.Body)
	return r.Reply.Type + " " + preview(b, 400)
}
