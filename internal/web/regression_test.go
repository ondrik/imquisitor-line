package web

// Regression tests for bugs found in a code review. A test that starts with
// knownBug(t, N) guards issue #N, which is still open: it is skipped unless
// IMQL_KNOWN_BUGS=1 (and then fails). Remove the knownBug line with the fix.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/ondrik/imquisitor-line/internal/app"
)

// mediaBackend serves every media ID as data with the given Content-Type.
// The app takes a received file's type from the sender-chosen file name, so
// a file named a.html comes with "text/html; charset=utf-8".
type mediaBackend struct {
	fakeBackend
	data, mime string
}

func (h *mediaBackend) Media(context.Context, string, bool) ([]byte, string, error) {
	return []byte(h.data), h.mime, nil
}

// #11: sender-controlled HTML, SVG or XML must not be served inline on the
// helper's origin without a sandbox CSP or Content-Disposition: attachment.
func TestMediaNotServedAsActiveContent(t *testing.T) {
	for _, c := range []struct{ data, mime string }{
		{"<script>fetch('/api/chats')</script>", "text/html; charset=utf-8"},
		{`<svg xmlns="http://www.w3.org/2000/svg"><script>fetch('/api/chats')</script></svg>`, "image/svg+xml"},
		{"<x:script xmlns:x='http://www.w3.org/1999/xhtml'>fetch('/api/chats')</x:script>", "text/xml; charset=utf-8"},
	} {
		s := New(&mediaBackend{fakeBackend{hub: app.NewHub()}, c.data, c.mime}, testSecret, testPort, zerolog.Nop())
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:29999/api/media/591234567890123456", nil)
		req.AddCookie(cookie())
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		ct, csp, cd := w.Header().Get("Content-Type"), w.Header().Get("Content-Security-Policy"), w.Header().Get("Content-Disposition")
		active := strings.HasPrefix(ct, "text/html") || strings.Contains(ct, "svg") || strings.Contains(ct, "xml")
		if w.Code == http.StatusOK && active && !strings.Contains(csp, "sandbox") && !strings.HasPrefix(cd, "attachment") {
			t.Errorf("%s served inline as %q on the app origin without a sandbox CSP (CSP %q, Content-Disposition %q)", c.mime, ct, csp, cd)
		}
	}
}

// manyChats is fakeBackend with n chats; it counts how many chat rows
// Chats() builds in total.
type manyChats struct {
	*fakeBackend
	chats []app.Chat
	ids   map[string]bool
	rows  atomic.Int64
}

func (m *manyChats) Chats() []app.Chat {
	m.rows.Add(int64(len(m.chats)))
	return append([]app.Chat(nil), m.chats...)
}

func (m *manyChats) HasChat(id string) bool { return m.ids[id] }

func (m *manyChats) Avatar(context.Context, string) ([]byte, string, error) {
	return []byte("\x89PNG"), "image/png", nil
}

// #64: loading the chat list makes the UI fetch one avatar per chat.
// Checking that the chat exists must not rebuild the whole chat list for
// every request.
func TestAvatarRequestsDoNotRebuildChatList(t *testing.T) {
	const n = 1000
	m := &manyChats{fakeBackend: &fakeBackend{hub: app.NewHub()}, ids: map[string]bool{}}
	for i := range n {
		id := fmt.Sprintf("u%d", i)
		m.chats = append(m.chats, app.Chat{ID: id, HasAvatar: true})
		m.ids[id] = true
	}
	s := New(m, testSecret, testPort, zerolog.Nop())
	for _, c := range m.chats {
		rec := do(s, http.MethodGet, "/api/avatar/"+c.ID, "127.0.0.1:29999",
			func(r *http.Request) { r.AddCookie(cookie()) })
		if rec.Code != http.StatusOK {
			t.Fatalf("avatar %s: %d", c.ID, rec.Code)
		}
	}
	if rec := do(s, http.MethodGet, "/api/avatar/u-unknown", "127.0.0.1:29999",
		func(r *http.Request) { r.AddCookie(cookie()) }); rec.Code != http.StatusNotFound {
		t.Errorf("avatar of an unknown chat: %d, want 404", rec.Code)
	}
	if got := m.rows.Load(); got > 2*n {
		t.Fatalf("%d avatar requests built %d chat rows (O(n^2)); want O(n)", n, got)
	}
}
