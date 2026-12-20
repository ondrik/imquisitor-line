package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

func TestTitle(t *testing.T) {
	for total, want := range map[int]string{0: "LINE", 1: "(1) LINE", 42: "(42) LINE"} {
		if got := Title(total); got != want {
			t.Errorf("Title(%d) = %q, want %q", total, got, want)
		}
	}
}

func TestUnread(t *testing.T) {
	u := NewUnread()
	u.Reset(map[string]int{"a": 2, "b": 0, "c": 3})
	if u.Total() != 5 || u.Get("b") != 0 {
		t.Fatalf("after reset: total %d", u.Total())
	}
	u.Add("a", 1)
	u.Add("d", 1)
	u.Add("e", 0)
	if u.Total() != 7 || u.Get("a") != 3 {
		t.Fatalf("after add: total %d, a %d", u.Total(), u.Get("a"))
	}
	if !u.Clear("a") || u.Clear("a") || u.Clear("zzz") {
		t.Fatal("Clear should report only chats that had unread messages")
	}
	if u.Total() != 4 || Title(u.Total()) != "(4) LINE" {
		t.Fatalf("after clear: total %d", u.Total())
	}
	u.Reset(nil)
	if u.Total() != 0 || Title(u.Total()) != "LINE" {
		t.Fatal("reset to empty")
	}
}

func TestStatusTitleFollowsUnread(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(st, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if s := a.Status(); s.LoggedIn || s.Title != "LINE" || s.Login.Step != StepIdle {
		t.Fatalf("fresh status: %+v", s)
	}
	events, unsubscribe := a.Subscribe()
	defer unsubscribe()
	a.unread.Add("u1", 2)
	a.publishUnread()
	evt := <-events
	if evt.Type != EventUnread || evt.Unread != 2 || evt.Title != "(2) LINE" {
		t.Fatalf("event %+v", evt)
	}
	if s := a.Status(); s.Unread != 2 || s.Title != "(2) LINE" {
		t.Fatalf("status %+v", s)
	}
}

func TestMessageText(t *testing.T) {
	cases := []struct {
		msg    line.Message
		body   string
		failed bool
		want   string
		ph     bool
	}{
		{line.Message{ContentType: contentText}, `{"text":"hello"}`, false, "hello", false},
		{line.Message{ContentType: contentText}, "plain", false, "plain", false},
		{line.Message{ContentType: contentText}, "", true, textCouldNotDecrypt, true},
		{line.Message{ContentType: contentSticker}, "", false, "[Sticker]", true},
		{line.Message{ContentType: contentImage}, "", false, "[Image]", true},
		{line.Message{ContentType: contentFile, ContentMetadata: map[string]string{"FILE_NAME": "a.pdf"}}, "", false, "[File: a.pdf]", true},
		{line.Message{ContentType: contentLocation}, `{"location":{"title":"Home"}}`, false, "[Location: Home]", true},
		{line.Message{ContentType: contentText, ContentMetadata: map[string]string{"ORGCONTP": "POSTNOTIFICATION"}}, "x", false, "[Post]", true},
		{line.Message{ContentType: 99}, "", false, "[Unsupported message]", true},
	}
	for _, c := range cases {
		got, ph := messageText(&c.msg, c.body, c.failed)
		if got != c.want || ph != c.ph {
			t.Errorf("messageText(type %d, %q) = %q, %v; want %q, %v", c.msg.ContentType, c.body, got, ph, c.want, c.ph)
		}
	}
}

func TestChatIDAndDisplayable(t *testing.T) {
	in := &line.Message{From: "uPeer", To: "uMe", ToType: 0}
	if got := chatIDForMessage(in, opReceiveMessage, "uMe"); got != "uPeer" {
		t.Errorf("incoming DM chat = %q", got)
	}
	out := &line.Message{From: "uMe", To: "uPeer", ToType: 0}
	if got := chatIDForMessage(out, opSendMessage, "uMe"); got != "uPeer" {
		t.Errorf("outgoing DM chat = %q", got)
	}
	if got := chatIDForMessage(out, 0, "uMe"); got != "uPeer" {
		t.Errorf("history DM chat = %q", got)
	}
	grp := &line.Message{From: "uPeer", To: "cGroup", ToType: 2}
	if got := chatIDForMessage(grp, opReceiveMessage, "uMe"); got != "cGroup" {
		t.Errorf("group chat = %q", got)
	}
	if isDisplayable(&line.Message{ContentType: contentSystem}) || !isDisplayable(&line.Message{ContentType: contentText}) {
		t.Error("isDisplayable")
	}
	if !needsDecryption(&line.Message{ContentType: contentText, Chunks: []string{"a"}}) ||
		needsDecryption(&line.Message{ContentType: contentText, Text: "plain"}) ||
		needsDecryption(&line.Message{ContentType: contentSticker, Chunks: []string{"a"}}) {
		t.Error("needsDecryption")
	}
	if toTypeFor("c1") != 2 || toTypeFor("r1") != 1 || toTypeFor("u1") != 0 || toTypeFor("") != 0 {
		t.Error("toTypeFor")
	}
}

func TestAppendMessageKeepsOrderAndCap(t *testing.T) {
	var msgs []Message
	for _, ts := range []int64{3, 1, 2} {
		msgs = appendMessage(msgs, Message{ID: string(rune('a' + ts)), Time: ts})
	}
	if msgs[0].Time != 1 || msgs[1].Time != 2 || msgs[2].Time != 3 {
		t.Fatalf("order: %+v", msgs)
	}
	for i := range maxCachedMessages + 10 {
		msgs = appendMessage(msgs, Message{Time: int64(100 + i)})
	}
	if len(msgs) != maxCachedMessages || msgs[len(msgs)-1].Time != int64(100+maxCachedMessages+9) {
		t.Fatalf("cap: len %d", len(msgs))
	}
}

func TestSanitizeErrorMasksSecrets(t *testing.T) {
	body, _ := json.Marshal(map[string]any{"accessToken": "SECRET1", "text": "private words", "chunks": []string{"x"}})
	err := errors.New("API error 400: " + string(body) + " Cookie: lct=SECRET2")
	got := sanitizeError(err)
	for _, secret := range []string{"SECRET1", "SECRET2", "private words"} {
		if strings.Contains(got, secret) {
			t.Errorf("sanitized error leaks %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "API error 400") {
		t.Errorf("sanitized error lost context: %s", got)
	}
}

func TestValidPicturePath(t *testing.T) {
	for p, want := range map[string]bool{
		"/0hAbC-_9x":   true,
		"/0hAbC/extra": true,
		"":             false,
		"0hAbC":        false,
		"/../etc":      false,
		"//evil.com/x": false,
		"/a?b":         false,
		"/a@b":         false,
	} {
		if got := validPicturePath(p); got != want {
			t.Errorf("validPicturePath(%q) = %v", p, got)
		}
	}
}

func TestReqSeqTracking(t *testing.T) {
	a := &App{sentReqSeqs: make(map[int]time.Time)}
	tracked := a.nextReqSeq(true)
	untracked := a.nextReqSeq(false)
	if tracked == untracked {
		t.Fatal("sequence numbers should differ")
	}
	if a.consumeReqSeq(int(untracked)) {
		t.Fatal("untracked sequence consumed")
	}
	if !a.consumeReqSeq(int(tracked)) || a.consumeReqSeq(int(tracked)) {
		t.Fatal("tracked sequence should be consumed exactly once")
	}
}

type blockingTransport struct{}

func (blockingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// StartQRLogin must not wait for LINE: the HTTP handler calls it.
func TestStartQRLoginReturnsImmediately(t *testing.T) {
	if raceEnabled {
		knownBug(t, 6) // the login goroutine reads newClient after the test restored it
	}
	orig := newClient
	newClient = func(token string) *line.Client {
		c := line.NewClient(token)
		c.HTTPClient = &http.Client{Transport: blockingTransport{}}
		return c
	}
	defer func() { newClient = orig }()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(st, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	done := make(chan error, 1)
	go func() { done <- a.StartQRLogin() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartQRLogin blocked")
	}
	if step := a.Status().Login.Step; step != StepStarting {
		t.Fatalf("step %q", step)
	}
	a.CancelLogin()
	if step := a.Status().Login.Step; step != StepIdle {
		t.Fatalf("after cancel: step %q", step)
	}
}

func TestCallInfo(t *testing.T) {
	cases := []struct {
		md     map[string]string
		fromMe bool
		want   string
		video  bool
	}{
		{map[string]string{"ORGCONTP": "CALL", "TYPE": "A", "DURATION": "125000"}, false, "Voice call · 2:05", false},
		{map[string]string{"ORGCONTP": "CALL", "TYPE": "V", "DURATION": "3725000"}, true, "Video call · 1:02:05", true},
		{map[string]string{"ORGCONTP": "CALL", "TYPE": "A", "DURATION": "0"}, false, "Missed voice call", false},
		{map[string]string{"ORGCONTP": "CALL", "TYPE": "V"}, true, "Unanswered video call", true},
	}
	for _, c := range cases {
		info, text := callInfo(c.md, c.fromMe)
		if text != c.want || info.Video != c.video {
			t.Errorf("callInfo(%v, %v) = %q, video %v; want %q, %v", c.md, c.fromMe, text, info.Video, c.want, c.video)
		}
	}
}

func TestReplyTarget(t *testing.T) {
	cases := []struct {
		msg  line.Message
		want string
	}{
		{line.Message{RelatedMessageID: "123", MessageRelationType: 3}, "123"},
		{line.Message{RelatedMessageID: "123"}, "123"},
		{line.Message{RelatedMessageID: "123", MessageRelationType: 2}, ""},
		{line.Message{ContentMetadata: map[string]string{"message_relation_server_message_id": "456"}}, "456"},
		{line.Message{}, ""},
	}
	for _, c := range cases {
		if got := replyTarget(&c.msg); got != c.want {
			t.Errorf("replyTarget(%+v) = %q, want %q", c.msg, got, c.want)
		}
	}
	for id, want := range map[string]bool{"591234567890123456": true, "local-1": false, "": false, "12a": false} {
		if validMessageID(id) != want {
			t.Errorf("validMessageID(%q) != %v", id, want)
		}
	}
}
