package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
	"github.com/ondrik/imquisitor-line/internal/suggestdump"
)

// debugCommand runs `imquisitor-line debug <what>`.
func debugCommand(st *store.Store, what string) error {
	switch what {
	case "suggest-dictionary":
		return debugSuggestDictionary(st)
	}
	return fmt.Errorf("unknown debug command %q; have: suggest-dictionary", what)
}

func debugSuggestDictionary(st *store.Store) error {
	sess, err := st.LoadSession()
	if err != nil {
		return err
	}
	if sess == nil || !sess.LoggedIn() {
		return errors.New("not logged in: log in to LINE in the helper first")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	c := line.NewClient(sess.AccessToken)
	var packs []string
	if profile, err := c.GetProfileContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "Could not read your LINE profile (if this says the token expired, open the helper once and retry):", redact(err.Error(), sess.AccessToken))
	} else if products, err := c.GetOwnedProducts(ctx, line.StickerShop, profile.RegionCode); err != nil {
		fmt.Fprintln(os.Stderr, "Could not list your sticker packs:", redact(err.Error(), sess.AccessToken))
	} else {
		for _, p := range products {
			packs = append(packs, p.ID)
		}
	}

	call := func(ctx context.Context, host, path string, body []byte) (int, map[string]string, []byte, error) {
		return legyRPC(ctx, sess.AccessToken, host, path, body)
	}
	dir := filepath.Join(st.Dir(), "suggest-dump", time.Now().Format("20060102-150405"))
	var out bytes.Buffer
	err = suggestdump.Run(ctx, call, download, packs, dir, io.MultiWriter(os.Stdout, &out))
	_ = os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(redact(out.String(), sess.AccessToken)), 0o600)
	return err
}

// redact removes the access token from text that is printed or saved.
func redact(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "<token>")
}

// legyRPC sends a Thrift Compact request to one of LINE's main servers the
// way CHRLINE does for a Chrome extension login (no transport encryption),
// returning non-200 answers too so they can be studied.
func legyRPC(ctx context.Context, token, host, path string, body []byte) (int, map[string]string, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-thrift; protocol=TCOMPACT")
	req.Header.Set("Accept", "application/x-thrift")
	req.Header.Set("User-Agent", line.UserAgent)
	req.Header.Set("Origin", "chrome-extension://ophjlpahpchlmihnnnihgmmeilfjmjjc")
	req.Header.Set("x-line-application", "CHROMEOS\t"+line.ExtensionVersion+"\tChrome_OS")
	req.Header.Set("x-line-chrome-version", line.ExtensionVersion)
	req.Header.Set("x-lal", "en_US")
	req.Header.Set("x-lpv", "1")
	req.Header.Set("x-line-access", token)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, nil, errors.New(redact(err.Error(), token))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	return resp.StatusCode, keptHeaders(resp.Header, token), data, err
}

// keptHeaders keeps the response headers that say how LINE handled a
// request (x-lc is its result code), never anything carrying the token.
func keptHeaders(h http.Header, token string) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		k = strings.ToLower(k)
		if k != "content-type" && !strings.HasPrefix(k, "x-l") {
			continue
		}
		if strings.Contains(k, "access") || strings.Contains(k, "token") || strings.Contains(k, "cookie") {
			continue
		}
		out[k] = redact(strings.Join(v, ", "), token)
	}
	return out
}

// download fetches a file a LINE answer points to, without credentials.
func download(ctx context.Context, u string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", line.UserAgent)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	return data, resp.Header.Get("Content-Type"), err
}
