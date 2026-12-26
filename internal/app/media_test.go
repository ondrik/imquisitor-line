package app

import (
	"bytes"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	"github.com/beeper/line/pkg/line"
)

func TestDecryptMedia(t *testing.T) {
	km := bytes.Repeat([]byte{7}, 32)
	plain := []byte("\xff\xd8\xff\xe0 fake jpeg")
	enc, err := encryptMediaWithKey(plain, base64.StdEncoding.EncodeToString(km))
	if err != nil {
		t.Fatal(err)
	}
	got, err := decryptMedia(enc, base64.StdEncoding.EncodeToString(km))
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decryptMedia = %q, %v", got, err)
	}
	if _, err := decryptMedia([]byte("short"), base64.StdEncoding.EncodeToString(km)); err == nil {
		t.Error("short data accepted")
	}
}

func TestMediaKeys(t *testing.T) {
	keys, enc, err := mediaKeys(`{"keyMaterial":"a","OID":"x"}`, map[string]string{"ENC_KM": "b"})
	if err != nil || !enc || len(keys) != 2 || keys[0] != "a" || keys[1] != "b" {
		t.Errorf("keys = %v %v %v", keys, enc, err)
	}
	if keys, enc, err := mediaKeys("", nil); err != nil || enc || keys != nil {
		t.Errorf("plain media = %v %v %v", keys, enc, err)
	}
	if _, _, err := mediaKeys(`{"keyMaterial":""}`, nil); err == nil {
		t.Error("declared but empty key accepted")
	}
}

func TestMediaInfoFor(t *testing.T) {
	a := &App{media: newMediaStore()}
	img := &line.Message{ID: "100", ContentType: contentImage, ContentMetadata: map[string]string{
		"OID": "oid1", "MEDIA_CONTENT_INFO": `{"width":640,"height":480,"extension":"png"}`}}
	info := a.mediaInfoFor(img, `{"keyMaterial":"k"}`)
	if info == nil || info.Kind != "image" || info.Width != 640 || info.Preview {
		t.Fatalf("image info = %+v", info)
	}
	ref := a.media.ref("100")
	if ref.oid != "oid1" || ref.sid != "emi" || ref.plain || ref.mime != "image/png" || !ref.encrypted {
		t.Errorf("image ref = %+v", ref)
	}
	vid := &line.Message{ID: "101", ContentType: contentVideo, ContentMetadata: map[string]string{"DURATION": "4000"}}
	info = a.mediaInfoFor(vid, "")
	if info == nil || info.Kind != "video" || !info.Preview || info.Duration != 4000 {
		t.Fatalf("video info = %+v", info)
	}
	if ref := a.media.ref("101"); !ref.plain || ref.sid != "m" || ref.oid != "101" || ref.encrypted {
		t.Errorf("plain video ref = %+v", ref)
	}
	if a.mediaInfoFor(&line.Message{ID: "102", ContentType: contentText}, "") != nil {
		t.Error("text got media")
	}
}

func TestFileMediaInfo(t *testing.T) {
	a := &App{media: newMediaStore()}
	enc := &line.Message{ID: "200", ContentType: contentFile, ContentMetadata: map[string]string{
		"OID": "oid2", "FILE_SIZE": "123456", "FILE_EXPIRE_TIMESTAMP": "1800000000"}}
	info := a.mediaInfoFor(enc, `{"keyMaterial":"k","fileName":"../paper (1).pdf"}`)
	if info == nil || info.Kind != "file" || info.Name != "paper (1).pdf" || info.Size != 123456 ||
		info.Expires != 1800000000000 {
		t.Fatalf("encrypted file info = %+v", info)
	}
	ref := a.media.ref("200")
	if ref.oid != "oid2" || ref.sid != "emf" || ref.plain || !ref.encrypted || ref.mime != "application/pdf" {
		t.Errorf("encrypted file ref = %+v", ref)
	}
	plain := &line.Message{ID: "201", ContentType: contentFile, ContentMetadata: map[string]string{"FILE_NAME": "notes"}}
	info = a.mediaInfoFor(plain, "")
	if info == nil || info.Name != "notes" || info.Size != 0 {
		t.Fatalf("plain file info = %+v", info)
	}
	if ref := a.media.ref("201"); !ref.plain || ref.sid != "m" || ref.oid != "201" ||
		ref.mime != "application/octet-stream" {
		t.Errorf("plain file ref = %+v", ref)
	}
}

func TestMediaCacheEviction(t *testing.T) {
	s := newMediaStore()
	big := make([]byte, maxMediaCacheBytes/4)
	for i := range 5 {
		s.store(string(rune('a'+i)), cachedMedia{data: big})
	}
	if _, ok := s.cached("a"); ok {
		t.Error("oldest entry not evicted")
	}
	if _, ok := s.cached("e"); !ok {
		t.Error("newest entry missing")
	}
	if s.bytes > maxMediaCacheBytes {
		t.Errorf("cache holds %d bytes", s.bytes)
	}
}

func TestStickerURLs(t *testing.T) {
	got := stickerURLs(map[string]string{"STKID": "52002734", "STKOPT": "A"})
	if len(got) != 2 || got[0] != "https://stickershop.line-scdn.net/stickershop/v1/sticker/52002734/android/sticker_animation.png" ||
		got[1] != "https://stickershop.line-scdn.net/stickershop/v1/sticker/52002734/android/sticker.png" {
		t.Errorf("animated = %v", got)
	}
	if got := stickerURLs(map[string]string{"STKID": "1", "STKHASH": "a/b"}); got[0] != "https://stickershop.line-scdn.net/stickershop/v2/sticker/1/a%2Fb/android/sticker.png" {
		t.Errorf("hashed = %v", got)
	}
	if stickerURLs(map[string]string{"STKID": "../x"}) != nil || stickerURLs(nil) != nil {
		t.Error("bad sticker id accepted")
	}
}

func TestOldestCursor(t *testing.T) {
	msgs := []*line.Message{
		{ID: "3", CreatedTime: "3000", DeliveredTime: "3001"},
		{ID: "1", CreatedTime: "1000"},
		{ID: "2", CreatedTime: "2000", DeliveredTime: "2001"},
		nil,
	}
	c := oldestCursor(msgs)
	if c == nil || c.MessageID != "1" || c.DeliveredTime != "1000" {
		t.Errorf("cursor = %+v", c)
	}
	if oldestCursor(nil) != nil {
		t.Error("cursor for no messages")
	}
}

func TestSetPreviewSticker(t *testing.T) {
	var c Chat
	c.setPreview(Message{ID: "m1", FromMe: true, Text: "[Sticker]", Placeholder: true, Media: &MediaInfo{Kind: "sticker"}})
	if c.PreviewSticker != "m1" || c.Preview != "You: [Sticker]" {
		t.Fatalf("sticker preview = %q / %q", c.PreviewSticker, c.Preview)
	}
	c.setPreview(Message{ID: "m2", Text: "hello"})
	if c.PreviewSticker != "" || c.Preview != "hello" {
		t.Fatalf("text preview = %q / %q", c.PreviewSticker, c.Preview)
	}
}

func TestSetPreviewEmoji(t *testing.T) {
	var c Chat
	wonderful := InlineEmoji{Start: 6, End: 17, Product: "p", Emoji: "1"}
	c.setPreview(Message{ID: "m1", FromMe: true, Text: "Great (wonderful)", Emoji: []InlineEmoji{wonderful}})
	want := []InlineEmoji{{Start: 11, End: 22, Product: "p", Emoji: "1"}}
	if c.Preview != "You: Great (wonderful)" || !slices.Equal(c.PreviewEmoji, want) {
		t.Fatalf("mine: %q %+v", c.Preview, c.PreviewEmoji)
	}
	if got := c.Preview[11:22]; got != "(wonderful)" {
		t.Fatalf("offsets point at %q", got)
	}
	c.setPreview(Message{ID: "m2", Text: "Great (wonderful)", Emoji: []InlineEmoji{wonderful}})
	if !slices.Equal(c.PreviewEmoji, []InlineEmoji{wonderful}) {
		t.Fatalf("theirs: %+v", c.PreviewEmoji)
	}
	// Cut after 80 characters (an emoji in UTF-16 is 2 units): only the
	// first LINE emoji is still whole.
	text := strings.Repeat("😀", 70) + "(a)(bcdefgh)"
	first := InlineEmoji{Start: 140, End: 143, Product: "p", Emoji: "2"}
	cut := InlineEmoji{Start: 143, End: 152, Product: "p", Emoji: "3"}
	c.setPreview(Message{ID: "m3", Text: text, Emoji: []InlineEmoji{first, cut}})
	if !slices.Equal(c.PreviewEmoji, []InlineEmoji{first}) {
		t.Fatalf("cut: %+v (preview %q)", c.PreviewEmoji, c.Preview)
	}
	c.setPreview(Message{ID: "m4", Text: "plain"})
	if c.PreviewEmoji != nil {
		t.Fatalf("plain: %+v", c.PreviewEmoji)
	}
}

// LINE sends only the first 100 characters of a post: the post says so,
// links to the LINE app, and the chat list shows its start, not "[Post]".
func TestPostPreviewCutAndLink(t *testing.T) {
	long := "I'll check current guidance on feeding after a tongue-tie release, let-down, and latch pain, then pu"
	p := postOf(map[string]string{"text": long, "postEndUrl": "https://line.me/R/group/home/posts/post?homeId=c1&postId=2"})
	if !p.Cut || p.Text != long || p.URL != "https://line.me/R/group/home/posts/post?homeId=c1&postId=2" {
		t.Fatalf("long post = %+v, want cut, same text and the line.me URL", p)
	}
	if p := postOf(map[string]string{"text": "short", "postEndUrl": "https://evil.example/x"}); p.Cut || p.URL != "" {
		t.Fatalf("short post with a foreign URL = %+v, want not cut and no URL", p)
	}
	m := Message{Text: "[Post]", Placeholder: true, Post: &PostInfo{Kind: "post", Text: "Lunch\nat noon?"}}
	if got := previewText(m); got != "Post: Lunch at noon?" {
		t.Fatalf("previewText = %q, want %q", got, "Post: Lunch at noon?")
	}
	m.Post = &PostInfo{Kind: "album", Title: "Trip"}
	m.FromMe = true
	if got := previewText(m); got != "You: Album: Trip" {
		t.Fatalf("previewText = %q, want %q", got, "You: Album: Trip")
	}
	m.Post = &PostInfo{Kind: "note", Text: long, Cut: true}
	m.FromMe = false
	if got := previewText(m); !strings.HasPrefix(got, "Note: I'll check") || !strings.HasSuffix(got, "…") {
		t.Fatalf("previewText = %q, want the note's start, cut with …", got)
	}
}
