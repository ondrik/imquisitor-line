package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/beeper/line/pkg/line"
	"github.com/rs/zerolog"
)

func TestParseStickerKeywords(t *testing.T) {
	// The shape of a real productInfo.meta (pack 26162) plus the per-sticker
	// fields this looks for; IDs come as numbers or strings.
	meta := `{"packageId":26162,"onSale":true,"validDays":0,"title":{"en":"Cats"},"author":{"en":"A"},
		"price":[{"country":"@@","currency":"NLC","symbol":"NLC","price":50}],
		"stickers":[
			{"id":101,"width":370,"height":320,"text":"Díky moc!","keywords":["thanks","Thank you"]},
			{"id":"102","width":370,"height":320,"keywords":["LOVE","love"]},
			{"id":103,"width":370,"height":320},
			{"id":"../x","keywords":["bad"]}],
		"hasAnimation":false,"hasSound":false,"stickerResourceType":"STATIC"}`
	kw, err := parseStickerKeywords([]byte(meta))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"101": {"thanks", "thank you", "diky", "moc"}, "102": {"love"}}
	if len(kw) != len(want) {
		t.Fatalf("keywords = %q, want %q", kw, want)
	}
	for id, w := range want {
		if !slices.Equal(kw[id], w) {
			t.Errorf("sticker %s: %q, want %q", id, kw[id], w)
		}
	}
	// What LINE's CDN serves today: no keywords, no error.
	if kw, err := parseStickerKeywords([]byte(`{"packageId":789,"stickers":[{"id":10855,"width":370,"height":320}],"stickerResourceType":"STATIC"}`)); err != nil || len(kw) != 0 {
		t.Errorf("meta without keywords: %v %v", kw, err)
	}
	for _, bad := range []string{`not json`, `{"packageId":1}`, `{"stickers":{"id":1}}`} {
		if _, err := parseStickerKeywords([]byte(bad)); err == nil {
			t.Errorf("parseStickerKeywords(%s) accepted", bad)
		}
	}
}

func TestSuggestQuery(t *testing.T) {
	for q, want := range map[string]string{"Díky": "diky", " love ": "love", "a": "", "ok1": "", "@an": "", strings.Repeat("x", 31): "", "ŽLUŤOUČKÝ": "zlutoucky"} {
		if got := suggestQuery(q); got != want {
			t.Errorf("suggestQuery(%q) = %q, want %q", q, got, want)
		}
	}
}

// stickerShop is a fake LINE that owns sticker packs 1 (stickers 10-12) and
// 2 (20-21); metas maps a pack ID to its productInfo.meta (missing: 404).
type stickerShop struct {
	mu         sync.Mutex
	metas      map[string]string
	metaFetch  int
	productErr bool
}

func (s *stickerShop) install(t *testing.T, a *App) {
	pack := func(id string, start, size int) map[string]any {
		return map[string]any{"id": id, "name": "Pack " + id, "latestVersion": 3, "validUntil": -1,
			"productTypeSummary": map[string]any{"stickerSummary": map[string]any{"stickerResourceType": 1,
				"stickerIdRanges": []any{map[string]any{"start": start, "size": size}}}}}
	}
	f := &fakeLINE{
		handlers: map[string]func([]byte) any{
			"getProfile": func([]byte) any { return line.Profile{Mid: "uSelf", RegionCode: "JP"} },
		},
		raw: map[string]func(r *http.Request) *http.Response{
			"getOwnedProductSummaries": func(r *http.Request) *http.Response {
				s.mu.Lock()
				fail := s.productErr
				s.mu.Unlock()
				if fail {
					return jsonResp(r, 200, `{"code":10051,"message":"RESPONSE_ERROR","data":{"name":"ShopException","code":1}}`)
				}
				return jsonResp(r, 200, mustJSON(map[string]any{"code": 0, "data": map[string]any{"totalSize": 2,
					"productList": []any{pack("1", 10, 3), pack("2", 20, 2)}}}))
			},
			"productInfo.meta": func(r *http.Request) *http.Response {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.metaFetch++
				for id, meta := range s.metas {
					if strings.Contains(r.URL.Path, "/stickershop/v1/product/"+id+"/") {
						return jsonResp(r, 200, meta)
					}
				}
				return jsonResp(r, 404, "{}")
			},
		},
	}
	installFakeLINE(t, f)
	a.http = &http.Client{Transport: f}
}

func TestSuggestStickers(t *testing.T) {
	a := newLoggedInApp(t)
	var logs bytes.Buffer
	a.log = zerolog.New(&logs).Level(zerolog.DebugLevel)
	shop := &stickerShop{metas: map[string]string{
		// Pack 1: 10 "love", 11 "lovely day", 99 (not in the owned range) "love".
		"1": `{"stickers":[{"id":10,"keywords":["love"]},{"id":11,"text":"Lovely day"},{"id":99,"keywords":["love"]}]}`,
		// Pack 2: broken metadata.
		"2": `<html>`,
	}}
	shop.install(t, a)
	ctx := context.Background()

	got := a.SuggestStickers(ctx, "Love")
	want := []SuggestedSticker{{"1", "10"}, {"1", "11"}}
	if !got.Available || !slices.Equal(got.Stickers, want) {
		t.Errorf("love: %+v, want %+v (exact first, owned only)", got, want)
	}
	if got := a.SuggestStickers(ctx, "lovel"); !slices.Equal(got.Stickers, want[1:]) {
		t.Errorf("lovel: %+v", got)
	}
	if got := a.SuggestStickers(ctx, "x"); !got.Available || len(got.Stickers) != 0 {
		t.Errorf("one letter: %+v", got)
	}
	if shop.metaFetch != 2 {
		t.Errorf("metadata fetched %d times, want once per pack", shop.metaFetch)
	}
	if n := strings.Count(logs.String(), "can't read the pack's metadata"); n != 1 {
		t.Errorf("the broken pack was logged %d times:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "tok") {
		t.Errorf("the log has the token:\n%s", logs.String())
	}
}

func TestSuggestStickersSilentFailures(t *testing.T) {
	a := newLoggedInApp(t)
	var logs bytes.Buffer
	a.log = zerolog.New(&logs).Level(zerolog.DebugLevel)
	// Packs without keywords (as LINE serves them) or without metadata.
	shop := &stickerShop{metas: map[string]string{"1": `{"packageId":1,"stickers":[{"id":10,"width":370,"height":320}]}`}}
	shop.install(t, a)
	ctx := context.Background()
	for range 2 {
		if got := a.SuggestStickers(ctx, "love"); got.Available || got.Stickers == nil || len(got.Stickers) != 0 {
			t.Errorf("no keywords: %+v", got)
		}
	}
	if n := strings.Count(logs.String(), "no owned sticker pack has sticker keywords"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs.String())
	}

	// The shop failing: no suggestions, logged once.
	b := newLoggedInApp(t)
	logs.Reset()
	b.log = zerolog.New(&logs).Level(zerolog.DebugLevel)
	failing := &stickerShop{productErr: true}
	failing.install(t, b)
	for range 2 {
		if got := b.SuggestStickers(ctx, "love"); got.Available || len(got.Stickers) != 0 {
			t.Errorf("shop error: %+v", got)
		}
	}
	if n := strings.Count(logs.String(), "can't list the sticker packs"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "tok") {
		t.Errorf("the log has the token:\n%s", logs.String())
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
