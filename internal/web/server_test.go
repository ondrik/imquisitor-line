package web

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
	mu   sync.Mutex
	sent []string
	hub  *app.Hub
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
func (f *fakeBackend) Send(_ context.Context, chat, text string) (*app.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, chat+":"+text)
	return &app.Message{ID: "m2", Text: text}, nil
}
func (f *fakeBackend) MarkRead(context.Context, string) error { return nil }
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
