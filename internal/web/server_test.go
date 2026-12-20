package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ondrik/imquisitor-line/internal/app"
)

const (
	testPort   = 29999
	testSecret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type fakeBackend struct {
	mu        sync.Mutex
	sent      []string
	sentEmoji [][]app.InlineEmoji
	files     []string
	reacted   []string
	stickers  []string
	muted     []string
	forwarded []string
	suggestQ  []string
	hub       *app.Hub
}

func (f *fakeBackend) Status() app.Status {
	return app.Status{Login: app.LoginState{Step: app.StepIdle}, Title: "LINE"}
}
func (f *fakeBackend) Chats() []app.Chat {
	return []app.Chat{{ID: "u1", Name: "Alice"}, {ID: "u1_x-y:z", Name: "Odd ID"}}
}
func (f *fakeBackend) Messages(context.Context, string) ([]app.Message, error) {
	return []app.Message{{ID: "m1", Text: "hi"}}, nil
}
func (f *fakeBackend) OlderMessages(context.Context, string) ([]app.Message, bool, error) {
	return []app.Message{{ID: "m0", Text: "older"}}, false, nil
}
func (f *fakeBackend) Send(_ context.Context, chat, text, replyTo string, _ []app.Mention, emoji []app.InlineEmoji) (*app.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sentEmoji = append(f.sentEmoji, emoji)
	if replyTo != "" {
		text += " (reply to " + replyTo + ")"
	}
	f.sent = append(f.sent, chat+":"+text)
	return &app.Message{ID: "m2", Text: text}, nil
}
func (f *fakeBackend) SendFile(_ context.Context, chat, name string, data []byte) (*app.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files = append(f.files, chat+":"+name+":"+string(data))
	return &app.Message{ID: "m3", Text: "[Image]", Placeholder: true, Media: &app.MediaInfo{Kind: "image"}}, nil
}
func (f *fakeBackend) MarkRead(context.Context, string) error { return nil }
func (f *fakeBackend) React(_ context.Context, chat, msg string, c app.ReactionChoice) error {
	f.reacted = append(f.reacted, chat+"/"+msg+"/"+strconv.Itoa(c.Type)+c.Product+c.Emoji)
	return nil
}
func (f *fakeBackend) SetMuted(chat string, muted bool) error {
	f.muted = append(f.muted, chat+"/"+strconv.FormatBool(muted))
	return nil
}
func (f *fakeBackend) AcceptInvite(context.Context, string) error   { return nil }
func (f *fakeBackend) DeclineInvite(context.Context, string) error  { return nil }
func (f *fakeBackend) Reads(string) map[string]int64                { return nil }
func (f *fakeBackend) Unsend(context.Context, string, string) error { return nil }
func (f *fakeBackend) Friends(context.Context) ([]app.Person, error) {
	return []app.Person{{MID: "u3", Name: "Ann"}}, nil
}
func (f *fakeBackend) FindUser(_ context.Context, id string) (*app.Person, error) {
	return &app.Person{MID: "u4", Name: id}, nil
}
func (f *fakeBackend) OpenChat(_ context.Context, mid string) (*app.Chat, error) {
	return &app.Chat{ID: mid}, nil
}
func (f *fakeBackend) Forward(_ context.Context, from, msg, to string) (*app.Message, error) {
	f.forwarded = append(f.forwarded, from+"/"+msg+"->"+to)
	return &app.Message{ID: "10", ChatID: to}, nil
}
func (f *fakeBackend) Preview(context.Context, string) (*app.LinkPreview, error) { return nil, nil }
func (f *fakeBackend) LinkImage(context.Context, string) ([]byte, string, error) {
	return nil, "", app.ErrUnknownMedia
}
func (f *fakeBackend) Sticon(context.Context, string, string) ([]byte, string, error) {
	return nil, "", app.ErrUnknownMedia
}
func (f *fakeBackend) StickerPacks(context.Context) ([]app.StickerPack, error) {
	return []app.StickerPack{{ID: "1", Name: "Pack", Stickers: []string{"10", "11"}}}, nil
}
func (f *fakeBackend) SuggestStickers(_ context.Context, q string) app.StickerSuggestions {
	f.suggestQ = append(f.suggestQ, q)
	return app.StickerSuggestions{Available: true, Stickers: []app.SuggestedSticker{{Pack: "1", Sticker: "10"}}}
}
func (f *fakeBackend) EmojiPacks(context.Context) ([]app.EmojiPack, error) {
	return []app.EmojiPack{{ID: "p1", Name: "Pack", Emoji: []app.EmojiItem{{ID: "001", Text: "(smile)"}}}}, nil
}
func (f *fakeBackend) StickerImage(context.Context, string, string) ([]byte, string, error) {
	return []byte("\x89PNG"), "image/png", nil
}
func (f *fakeBackend) SendSticker(_ context.Context, chat, pack, sticker, replyTo string) (*app.Message, error) {
	f.stickers = append(f.stickers, chat+"/"+pack+"/"+sticker+"/"+replyTo)
	return &app.Message{ID: "9", ChatID: chat, FromMe: true, Text: "[Sticker]"}, nil
}
func (f *fakeBackend) Members(context.Context, string) ([]app.Member, error) {
	return []app.Member{{MID: "u2", Name: "Aiko"}}, nil
}
func (f *fakeBackend) UserAvatar(context.Context, string) ([]byte, string, error) {
	return nil, "", io.EOF
}

func (f *fakeBackend) Avatar(context.Context, string) ([]byte, string, error) {
	return nil, "", io.EOF
}
func (f *fakeBackend) Media(_ context.Context, id string, _ bool) ([]byte, string, error) {
	if id != "m1" {
		return nil, "", app.ErrUnknownMedia
	}
	return []byte("0123456789"), "video/mp4", nil
}
func (f *fakeBackend) StartQRLogin() error                  { return nil }
func (f *fakeBackend) StartEmailLogin(string, string) error { return nil }
func (f *fakeBackend) CancelLogin()                         {}
func (f *fakeBackend) QRCodePNG() []byte                    { return nil }
func (f *fakeBackend) Logout(context.Context) error         { return nil }
func (f *fakeBackend) Subscribe() (<-chan app.Event, func()) {
	return f.hub.Subscribe()
}

func newTestServer() (*Server, *fakeBackend) {
	fb := &fakeBackend{hub: app.NewHub()}
	return New(fb, testSecret, testPort, zerolog.Nop()), fb
}

func cookie() *http.Cookie {
	return &http.Cookie{Name: "imql_29999", Value: testSecret}
}

func do(s *Server, method, target, host string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(`{"text":"hello"}`)
	}
	req := httptest.NewRequest(method, target, body)
	req.Host = host
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestHostCheck(t *testing.T) {
	s, _ := newTestServer()
	withCookie := func(r *http.Request) { r.AddCookie(cookie()) }
	for host, want := range map[string]int{
		"127.0.0.1:29999":      http.StatusOK,
		"localhost:29999":      http.StatusOK,
		"evil.example:29999":   http.StatusMisdirectedRequest,
		"127.0.0.1":            http.StatusMisdirectedRequest,
		"127.0.0.1:80":         http.StatusMisdirectedRequest,
		"localhost.evil:29999": http.StatusMisdirectedRequest,
	} {
		if got := do(s, http.MethodGet, "/api/state", host, withCookie).Code; got != want {
			t.Errorf("host %q: status %d, want %d", host, got, want)
		}
	}
}

func TestKeyExchangeSetsCookie(t *testing.T) {
	s, _ := newTestServer()
	rec := do(s, http.MethodGet, "/?key=wrong", "127.0.0.1:29999", nil)
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("wrong key: %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
	rec = do(s, http.MethodGet, "/?key="+testSecret, "127.0.0.1:29999", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("key exchange: %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies: %v", cookies)
	}
	c := cookies[0]
	if c.Name != "imql_29999" || c.Value != testSecret || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Fatalf("cookie attributes: %+v", c)
	}
}

func TestAuthRequired(t *testing.T) {
	s, _ := newTestServer()
	for _, path := range []string{"/", "/api/state", "/api/chats", "/api/events", "/api/chats/u1/messages", "/api/login/qr.png", "/api/avatar/u1"} {
		rec := do(s, http.MethodGet, path, "127.0.0.1:29999", nil)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s without cookie: %d", path, rec.Code)
		}
		rec = do(s, http.MethodGet, path, "127.0.0.1:29999", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "imql_29999", Value: "nope"})
		})
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s with bad cookie: %d", path, rec.Code)
		}
	}
	// The favicon is public (IMquisitor may fetch it without cookies).
	if rec := do(s, http.MethodGet, "/favicon.svg", "127.0.0.1:29999", nil); rec.Code != http.StatusOK {
		t.Errorf("favicon: %d", rec.Code)
	}
}

func TestOriginCheckOnStateChanges(t *testing.T) {
	s, fb := newTestServer()
	post := func(origin string) int {
		return do(s, http.MethodPost, "/api/chats/u1/send", "127.0.0.1:29999", func(r *http.Request) {
			r.AddCookie(cookie())
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
		}).Code
	}
	for origin, want := range map[string]int{
		"":                        http.StatusForbidden,
		"http://127.0.0.1:8080":   http.StatusForbidden,
		"http://evil.example":     http.StatusForbidden,
		"null":                    http.StatusForbidden,
		"https://127.0.0.1:29999": http.StatusForbidden,
		"http://127.0.0.1:29999":  http.StatusOK,
		"http://localhost:29999":  http.StatusOK,
	} {
		if got := post(origin); got != want {
			t.Errorf("origin %q: %d, want %d", origin, got, want)
		}
	}
	if len(fb.sent) != 2 || fb.sent[0] != "u1:hello" {
		t.Fatalf("sent: %v", fb.sent)
	}
	// JSON is required, so plain HTML forms can't post.
	rec := do(s, http.MethodPost, "/api/chats/u1/send", "127.0.0.1:29999", func(r *http.Request) {
		r.AddCookie(cookie())
		r.Header.Set("Origin", "http://127.0.0.1:29999")
		r.Header.Set("Content-Type", "text/plain")
	})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain post: %d", rec.Code)
	}
}

func TestInvalidChatID(t *testing.T) {
	s, _ := newTestServer()
	rec := do(s, http.MethodGet, "/api/chats/u1%2F..%2Fx/messages", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
		t.Errorf("bad chat id: %d", rec.Code)
	}
}

func TestIndexHasNonceCSP(t *testing.T) {
	s, _ := newTestServer()
	rec := do(s, http.MethodGet, "/", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK {
		t.Fatalf("index: %d", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	body := rec.Body.String()
	if strings.Contains(body, "{{NONCE}}") || !strings.Contains(csp, "script-src 'nonce-") {
		t.Fatalf("nonce not applied; CSP %q", csp)
	}
	nonce := csp[strings.Index(csp, "'nonce-")+7:]
	nonce = nonce[:strings.Index(nonce, "'")]
	if !strings.Contains(body, `<script nonce="`+nonce+`">`) {
		t.Fatal("script nonce does not match CSP")
	}
}

func TestEventStream(t *testing.T) {
	s, fb := newTestServer()
	ts := httptest.NewServer(s)
	defer ts.Close()
	defer s.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	req.Host = "127.0.0.1:29999"
	req.AddCookie(cookie())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		fb.hub.Publish(app.Event{Type: app.EventUnread, Unread: 3, Title: "(3) LINE"})
	}()
	r := bufio.NewReader(resp.Body)
	deadline := time.After(5 * time.Second)
	lines := make(chan string)
	go func() {
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				close(lines)
				return
			}
			lines <- l
		}
	}()
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream closed")
			}
			if strings.HasPrefix(l, "data: ") {
				if !strings.Contains(l, `"title":"(3) LINE"`) {
					t.Fatalf("event %q", l)
				}
				return
			}
		case <-deadline:
			t.Fatal("no event received")
		}
	}
}

func TestKnownChatWithUnusualID(t *testing.T) {
	s, _ := newTestServer()
	rec := do(s, http.MethodGet, "/api/chats/u1_x-y%3Az/messages", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK {
		t.Errorf("known chat with unusual id: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(s, http.MethodGet, "/api/chats/u2/messages", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown chat: %d", rec.Code)
	}
}

func TestMediaRange(t *testing.T) {
	s, _ := newTestServer()
	rec := do(s, http.MethodGet, "/api/media/m1", "127.0.0.1:29999", func(r *http.Request) {
		r.AddCookie(cookie())
		r.Header.Set("Range", "bytes=2-4")
	})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "234" || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Errorf("range: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	rec = do(s, http.MethodGet, "/api/media/nope", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown media: %d", rec.Code)
	}
	rec = do(s, http.MethodGet, "/api/media/m1", "127.0.0.1:29999", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("media without cookie: %d", rec.Code)
	}
}

func TestMediaSaveDisposition(t *testing.T) {
	s, _ := newTestServer()
	rec := do(s, http.MethodGet, "/api/media/m1?save=clip%20%22x%22.mp4", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="clip \"x\".mp4"` {
		t.Errorf("disposition = %q", got)
	}
}

func multipartBody(t *testing.T, field, name string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("note", "ignored"); err != nil {
		t.Fatal(err)
	}
	fw, err := mw.CreateFormFile(field, name)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(data)
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}

func postFile(s *Server, target string, body io.Reader, contentType, origin string, unknownLength bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, target, body)
	req.Host = "127.0.0.1:29999"
	req.Header.Set("Content-Type", contentType)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if unknownLength {
		req.ContentLength = -1
	}
	req.AddCookie(cookie())
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func jsonErrorOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("error Content-Type %q", ct)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error == "" {
		t.Errorf("error body %q: %v", rec.Body.String(), err)
	}
	return body.Error
}

func TestSendFile(t *testing.T) {
	s, fb := newTestServer()
	const origin = "http://127.0.0.1:29999"
	body, ct := multipartBody(t, "file", "photo.png", []byte("PNGDATA"))
	rec := postFile(s, "/api/chats/u1/files", body, ct, origin, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("send file: %d %s", rec.Code, rec.Body.String())
	}
	var msg app.Message
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil || msg.ID != "m3" || msg.Media == nil || msg.Media.Kind != "image" {
		t.Errorf("response %s: %v", rec.Body.String(), err)
	}
	if len(fb.files) != 1 || fb.files[0] != "u1:photo.png:PNGDATA" {
		t.Errorf("backend got %v", fb.files)
	}

	// Without the right Origin, or without the cookie, nothing is sent.
	for _, o := range []string{"", "http://evil.example", "http://127.0.0.1:1234", "null"} {
		body, ct := multipartBody(t, "file", "x.txt", []byte("x"))
		if rec := postFile(s, "/api/chats/u1/files", body, ct, o, false); rec.Code != http.StatusForbidden {
			t.Errorf("origin %q: %d", o, rec.Code)
		}
	}
	body, ct = multipartBody(t, "file", "x.txt", []byte("x"))
	req := httptest.NewRequest(http.MethodPost, "/api/chats/u1/files", body)
	req.Host = "127.0.0.1:29999"
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Origin", origin)
	noCookie := httptest.NewRecorder()
	s.ServeHTTP(noCookie, req)
	if noCookie.Code != http.StatusUnauthorized {
		t.Errorf("no cookie: %d", noCookie.Code)
	}

	body, ct = multipartBody(t, "file", "x.txt", []byte("x"))
	if rec := postFile(s, "/api/chats/nope/files", body, ct, origin, false); rec.Code != http.StatusNotFound {
		t.Errorf("unknown chat: %d", rec.Code)
	} else {
		jsonErrorOf(t, rec)
	}
	if rec := postFile(s, "/api/chats/u1/files", strings.NewReader(`{"text":"x"}`), "application/json", origin, false); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("JSON body: %d", rec.Code)
	}
	body, ct = multipartBody(t, "other", "x.txt", []byte("x"))
	if rec := postFile(s, "/api/chats/u1/files", body, ct, origin, false); rec.Code != http.StatusBadRequest {
		t.Errorf("no file part: %d", rec.Code)
	}
	body, ct = multipartBody(t, "file", "empty.txt", nil)
	if rec := postFile(s, "/api/chats/u1/files", body, ct, origin, false); rec.Code != http.StatusBadRequest {
		t.Errorf("empty file: %d", rec.Code)
	}
	if len(fb.files) != 1 {
		t.Errorf("rejected requests reached the backend: %v", fb.files)
	}
}

func TestSendFileSizeLimit(t *testing.T) {
	s, fb := newTestServer()
	const origin = "http://127.0.0.1:29999"
	exact := bytes.Repeat([]byte("a"), maxUploadBytes)
	body, ct := multipartBody(t, "file", "max.bin", exact)
	if rec := postFile(s, "/api/chats/u1/files", body, ct, origin, true); rec.Code != http.StatusOK {
		t.Fatalf("file of exactly the limit: %d %s", rec.Code, rec.Body.String())
	}
	big := append(exact, 'b')
	for _, unknownLength := range []bool{false, true} {
		body, ct := multipartBody(t, "file", "big.bin", big)
		rec := postFile(s, "/api/chats/u1/files", body, ct, origin, unknownLength)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("too large (unknown length %v): %d", unknownLength, rec.Code)
			continue
		}
		if msg := jsonErrorOf(t, rec); !strings.Contains(msg, "50 MB") {
			t.Errorf("error %q", msg)
		}
	}
	// A huge declared length is refused before reading the body.
	body, ct = multipartBody(t, "file", "x.txt", []byte("x"))
	req := httptest.NewRequest(http.MethodPost, "/api/chats/u1/files", body)
	req.Host = "127.0.0.1:29999"
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Origin", origin)
	req.AddCookie(cookie())
	req.ContentLength = 1 << 30
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("huge Content-Length: %d", rec.Code)
	}
	if len(fb.files) != 1 {
		t.Errorf("backend got %d files", len(fb.files))
	}
}

func postJSON(s *Server, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Host = "127.0.0.1:29999"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:29999")
	req.AddCookie(cookie())
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestReactAndSticker(t *testing.T) {
	s, fb := newTestServer()
	if rec := postJSON(s, "/api/chats/u1_x-y%3Az/react", `{"message":"123","type":3}`); rec.Code != http.StatusOK {
		t.Fatalf("react: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON(s, "/api/chats/u1_x-y%3Az/react", `{"message":"123","product":"abc","emoji":"001"}`); rec.Code != http.StatusOK {
		t.Fatalf("emoji react: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON(s, "/api/chats/u1_x-y%3Az/sticker", `{"pack":"1","sticker":"10","reply_to":"5"}`); rec.Code != http.StatusOK {
		t.Fatalf("sticker: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON(s, "/api/chats/u2/sticker", `{"pack":"1","sticker":"10"}`); rec.Code != http.StatusNotFound {
		t.Errorf("sticker to unknown chat: %d", rec.Code)
	}
	want := []string{"u1_x-y:z/123/3", "u1_x-y:z/123/0abc001"}
	if strings.Join(fb.reacted, ",") != strings.Join(want, ",") {
		t.Errorf("reactions = %v, want %v", fb.reacted, want)
	}
	if len(fb.stickers) != 1 || fb.stickers[0] != "u1_x-y:z/1/10/5" {
		t.Errorf("stickers = %v", fb.stickers)
	}
	rec := do(s, http.MethodGet, "/api/stickers", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stickers":["10","11"]`) {
		t.Errorf("sticker packs: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(s, http.MethodGet, "/api/stickers/suggest?q=D%C3%ADky", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"available":true,"stickers":[{"pack":"1","sticker":"10"}]}` ||
		len(fb.suggestQ) != 1 || fb.suggestQ[0] != "Díky" {
		t.Errorf("sticker suggestions: %d %s (q %v)", rec.Code, rec.Body.String(), fb.suggestQ)
	}
	if rec := do(s, http.MethodGet, "/api/stickers/suggest?q=hi", "127.0.0.1:29999", nil); rec.Code == http.StatusOK {
		t.Errorf("sticker suggestions without the cookie: %d", rec.Code)
	}
	rec = do(s, http.MethodGet, "/api/reactions", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"type":2`) {
		t.Errorf("reaction options: %d", rec.Code)
	}
	rec = do(s, http.MethodGet, "/api/sticon/a/b", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown sticon: %d", rec.Code)
	}
}

func TestMuteForwardPreview(t *testing.T) {
	s, fb := newTestServer()
	if rec := postJSON(s, "/api/chats/u1_x-y%3Az/mute", `{"muted":true}`); rec.Code != http.StatusOK {
		t.Fatalf("mute: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON(s, "/api/chats/u1_x-y%3Az/forward", `{"message":"5","to":"nope"}`); rec.Code != http.StatusNotFound {
		t.Errorf("forward to unknown chat: %d", rec.Code)
	}
	if rec := postJSON(s, "/api/chats/u1_x-y%3Az/forward", `{"message":"5","to":"u1_x-y:z"}`); rec.Code != http.StatusOK {
		t.Errorf("forward: %d %s", rec.Code, rec.Body.String())
	}
	if len(fb.muted) != 1 || fb.muted[0] != "u1_x-y:z/true" || len(fb.forwarded) != 1 {
		t.Errorf("muted %v forwarded %v", fb.muted, fb.forwarded)
	}
	rec := do(s, http.MethodGet, "/api/preview?url=https%3A%2F%2Fexample.com", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "null" {
		t.Errorf("preview: %d %q", rec.Code, rec.Body.String())
	}
	rec = do(s, http.MethodGet, "/api/chats/u1_x-y%3Az/reads", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "{}" {
		t.Errorf("reads: %d %q", rec.Code, rec.Body.String())
	}
}

// The emoji picker's list, and LINE emoji sent with a text reach the backend.
func TestEmojiPacksAndSendWithEmoji(t *testing.T) {
	s, fb := newTestServer()
	rec := do(s, http.MethodGet, "/api/emoji", "127.0.0.1:29999", func(r *http.Request) { r.AddCookie(cookie()) })
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"text":"(smile)"`) {
		t.Fatalf("emoji packs: %d %s", rec.Code, rec.Body.String())
	}
	rec = postJSON(s, "/api/chats/u1/send", `{"text":"hi (smile)","emoji":[{"start":3,"end":10,"product":"p1","emoji":"001"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("send: %d %s", rec.Code, rec.Body.String())
	}
	want := []app.InlineEmoji{{Start: 3, End: 10, Product: "p1", Emoji: "001"}}
	if len(fb.sentEmoji) != 1 || len(fb.sentEmoji[0]) != 1 || fb.sentEmoji[0][0] != want[0] {
		t.Errorf("emoji passed to the backend: %+v, want %+v", fb.sentEmoji, want)
	}
}
