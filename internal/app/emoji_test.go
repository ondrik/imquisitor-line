package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/beeper/line/pkg/line"
)

func TestEmojiText(t *testing.T) {
	for alt, want := range map[string]string{
		"smile":                 "(smile)",
		" happy face ":          "(happy face)",
		"":                      "(emoji)",
		"a)b":                   "(emoji)",
		"line\nbreak":           "(emoji)",
		strings.Repeat("x", 31): "(emoji)",
		"にこにこ":                  "(にこにこ)",
	} {
		if got := emojiText(alt); got != want {
			t.Errorf("emojiText(%q) = %q, want %q", alt, got, want)
		}
	}
}

func TestParseEmojiMeta(t *testing.T) {
	items, err := parseEmojiMeta([]byte(`{"orders":["001","002","001"],"altTexts":{"001":"smile"}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []EmojiItem{{"001", "(smile)"}, {"002", "(emoji)"}}
	if len(items) != len(want) || items[0] != want[0] || items[1] != want[1] {
		t.Errorf("items = %+v, want %+v", items, want)
	}
	for _, bad := range []string{`{"orders":[]}`, `{"orders":["../x"]}`, `not json`} {
		if _, err := parseEmojiMeta([]byte(bad)); err == nil {
			t.Errorf("parseEmojiMeta(%s) accepted", bad)
		}
	}
}

func TestCheckEmojiSpans(t *testing.T) {
	// "č" is one UTF-16 unit, "😀" two: "(smile)" starts at 4 and ends at 11.
	text := "č😀 (smile) and (wink)"
	ok := []InlineEmoji{{Start: 16, End: 22, Product: "p2", Emoji: "009"}, {Start: 4, End: 11, Product: "p1", Emoji: "001"}}
	got, err := checkEmojiSpans(text, ok, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Start != 4 || got[1].Start != 16 {
		t.Errorf("spans are not sorted: %+v", got)
	}
	if ok[0].Start != 16 {
		t.Error("the caller's slice was reordered")
	}
	span := func(s, e int) InlineEmoji { return InlineEmoji{Start: s, End: e, Product: "p1", Emoji: "001"} }
	tooMany := make([]InlineEmoji, maxSentEmoji+1)
	for i := range tooMany {
		tooMany[i] = span(0, 1)
	}
	for name, bad := range map[string][]InlineEmoji{
		"empty range":        {span(4, 4)},
		"backwards":          {span(5, 4)},
		"negative":           {span(-1, 2)},
		"past the end":       {span(16, 23)},
		"overlapping":        {span(4, 11), span(10, 12)},
		"splits a character": {span(2, 11)},
		"ends mid character": {span(0, 2)},
		"bad product":        {{Start: 4, End: 11, Product: "../x", Emoji: "001"}},
		"bad emoji":          {{Start: 4, End: 11, Product: "p1", Emoji: ""}},
		"too many":           tooMany,
	} {
		if _, err := checkEmojiSpans(text, bad, nil); err == nil {
			t.Errorf("%s: accepted %+v", name, bad)
		}
	}
	if _, err := checkEmojiSpans("@Ann (smile)", []InlineEmoji{span(2, 12)}, []Mention{{Start: 0, End: 4, MID: "u1"}}); err == nil {
		t.Error("an emoji overlapping a mention was accepted")
	}
	if got, err := checkEmojiSpans(text, nil, nil); err != nil || got != nil {
		t.Errorf("no emoji: %v, %v", got, err)
	}
}

func TestSticonMetadata(t *testing.T) {
	packs := map[string]*emojiPack{
		"p1": {EmojiPack: EmojiPack{ID: "p1"}, version: 3},
		"p2": {EmojiPack: EmojiPack{ID: "p2"}, version: 1, animated: true},
	}
	find := func(product, _ string) (*emojiPack, error) {
		if p := packs[product]; p != nil {
			return p, nil
		}
		return nil, errEmojiNotOwned
	}
	spans := []InlineEmoji{
		{Start: 4, End: 11, Product: "p1", Emoji: "001"},
		{Start: 12, End: 19, Product: "p2", Emoji: "009"},
		{Start: 20, End: 27, Product: "p1", Emoji: "002"},
	}
	replace, ownership, err := sticonMetadata(spans, find)
	if err != nil {
		t.Fatal(err)
	}
	wantReplace := `{"sticon":{"resources":[` +
		`{"S":4,"E":11,"productId":"p1","sticonId":"001","version":3,"resourceType":"STATIC"},` +
		`{"S":12,"E":19,"productId":"p2","sticonId":"009","version":1,"resourceType":"ANIMATION"},` +
		`{"S":20,"E":27,"productId":"p1","sticonId":"002","version":3,"resourceType":"STATIC"}]}}`
	if string(replace) != wantReplace {
		t.Errorf("REPLACE =\n%s\nwant\n%s", replace, wantReplace)
	}
	if ownership != `["p1","p2"]` {
		t.Errorf("STICON_OWNERSHIP = %s", ownership)
	}
	// The receive path reads what we send.
	if got := inlineEmoji("", map[string]string{"REPLACE": string(replace)}, 27); len(got) != 3 || got[1] != spans[1] {
		t.Errorf("read back: %+v", got)
	}
	if _, _, err := sticonMetadata([]InlineEmoji{{Start: 0, End: 1, Product: "p9", Emoji: "1"}}, find); !errors.Is(err, errEmojiNotOwned) {
		t.Errorf("emoji of a pack not owned: %v", err)
	}
	if r, o, err := sticonMetadata(nil, find); r != nil || o != "" || err != nil {
		t.Errorf("no emoji: %s %q %v", r, o, err)
	}
	payload, err := textPayload("hi (smile)", replace)
	if err != nil {
		t.Fatal(err)
	}
	if got := inlineEmoji(string(payload), nil, 27); len(got) != 3 {
		t.Errorf("E2EE payload %s: REPLACE not found inside", payload)
	}
	if p, _ := textPayload("hi", nil); string(p) != `{"text":"hi"}` {
		t.Errorf("payload without emoji: %s", p)
	}
}

// emojiShop is a fake LINE that owns one LINE emoji pack (p1, version 2,
// emoji 001 "smile" and 002) and records sent messages.
type emojiShop struct {
	mu        sync.Mutex
	sent      []line.Message
	metaFetch int
	sendErr   string
}

func (s *emojiShop) install(t *testing.T, a *App) {
	f := &fakeLINE{
		handlers: map[string]func([]byte) any{
			"getProfile": func([]byte) any { return line.Profile{Mid: "uSelf", RegionCode: "JP"} },
			"getOwnedProductSummaries": func(body []byte) any {
				if !strings.Contains(string(body), `"sticonshop"`) {
					return map[string]any{"productList": []any{}, "totalSize": 0}
				}
				return map[string]any{"totalSize": 1, "productList": []any{map[string]any{
					"id": "p1", "name": "Smiles", "latestVersion": 2, "validUntil": -1,
					"productTypeSummary": map[string]any{"sticonSummary": map[string]any{"sticonResourceType": 1}},
				}}}
			},
		},
		raw: map[string]func(r *http.Request) *http.Response{
			"meta.json": func(r *http.Request) *http.Response {
				s.mu.Lock()
				s.metaFetch++
				s.mu.Unlock()
				if !strings.Contains(r.URL.Path, "/sticonshop/v1/product/p1/") {
					return jsonResp(r, 404, "{}")
				}
				return jsonResp(r, 200, `{"orders":["001","002"],"altTexts":{"001":"smile"}}`)
			},
			"sendMessage": func(r *http.Request) *http.Response {
				var args []json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&args)
				var m line.Message
				if len(args) == 2 {
					_ = json.Unmarshal(args[1], &m)
				}
				s.mu.Lock()
				s.sent = append(s.sent, m)
				errBody := s.sendErr
				s.mu.Unlock()
				if errBody != "" {
					return jsonResp(r, 200, errBody)
				}
				return jsonResp(r, 200, `{"code":0,"data":{"id":"555","createdTime":1766230000000}}`)
			},
		},
	}
	installFakeLINE(t, f)
	a.http = &http.Client{Transport: f}
}

func TestSendWithLineEmoji(t *testing.T) {
	a := newLoggedInApp(t)
	shop := &emojiShop{}
	shop.install(t, a)
	ctx := context.Background()

	packs, err := a.EmojiPacks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(packs) != 1 || packs[0].ID != "p1" || len(packs[0].Emoji) != 2 || packs[0].Emoji[0].Text != "(smile)" {
		t.Fatalf("packs = %+v", packs)
	}

	text := "čau 😀 (smile)(emoji)"
	emoji := []InlineEmoji{{Start: 7, End: 14, Product: "p1", Emoji: "001"}, {Start: 14, End: 21, Product: "p1", Emoji: "002"}}
	m, err := a.Send(ctx, "c1", text, "", nil, emoji)
	if err != nil {
		t.Fatal(err)
	}
	if len(shop.sent) != 1 {
		t.Fatalf("sent %d messages", len(shop.sent))
	}
	got := shop.sent[0]
	if got.Text != text {
		t.Errorf("text = %q", got.Text)
	}
	wantReplace := `{"sticon":{"resources":[` +
		`{"S":7,"E":14,"productId":"p1","sticonId":"001","version":2,"resourceType":"STATIC"},` +
		`{"S":14,"E":21,"productId":"p1","sticonId":"002","version":2,"resourceType":"STATIC"}]}}`
	if got.ContentMetadata["REPLACE"] != wantReplace {
		t.Errorf("REPLACE = %s\nwant %s", got.ContentMetadata["REPLACE"], wantReplace)
	}
	if got.ContentMetadata["STICON_OWNERSHIP"] != `["p1"]` {
		t.Errorf("STICON_OWNERSHIP = %q", got.ContentMetadata["STICON_OWNERSHIP"])
	}
	if len(m.Emoji) != 2 || m.Emoji[0] != emoji[0] || m.Emoji[1] != emoji[1] {
		t.Errorf("the sent message shows emoji %+v", m.Emoji)
	}
	if shown := chatMessages(a, "c1"); len(shown) == 0 || len(shown[len(shown)-1].Emoji) != 2 {
		t.Errorf("the recorded message has no emoji: %+v", shown)
	}

	// Plain text: no emoji metadata.
	if _, err := a.Send(ctx, "c1", "(smile)", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if md := shop.sent[1].ContentMetadata; md["REPLACE"] != "" || md["STICON_OWNERSHIP"] != "" {
		t.Errorf("a message without emoji has emoji metadata: %v", md)
	}
	if shop.metaFetch != 1 {
		t.Errorf("meta.json fetched %d times", shop.metaFetch)
	}

	// An emoji of a pack the user doesn't own isn't sent.
	_, err = a.Send(ctx, "c1", "(x)", "", nil, []InlineEmoji{{Start: 0, End: 3, Product: "p9", Emoji: "001"}})
	if !errors.Is(err, errEmojiNotOwned) || len(shop.sent) != 2 {
		t.Errorf("unowned emoji: err %v, %d sent", err, len(shop.sent))
	}
	// Bad spans are rejected before anything is sent.
	if _, err := a.Send(ctx, "c1", "hi", "", nil, []InlineEmoji{{Start: 0, End: 5, Product: "p1", Emoji: "001"}}); err == nil {
		t.Error("an emoji past the end of the text was accepted")
	}

	// LINE refusing the emoji is said plainly.
	shop.mu.Lock()
	shop.sendErr = `{"code":10051,"message":"RESPONSE_ERROR","data":{"name":"TalkException","code":121,"reason":"sticon not owned"}}`
	shop.mu.Unlock()
	_, err = a.Send(ctx, "c1", "(smile)", "", nil, []InlineEmoji{{Start: 0, End: 7, Product: "p1", Emoji: "001"}})
	if err == nil || !strings.Contains(err.Error(), "don't own") {
		t.Errorf("not owned error: %v", err)
	}
}

func chatMessages(a *App, id string) []Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Message(nil), a.chats[id].messages...)
}
