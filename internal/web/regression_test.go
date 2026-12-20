package web

// Regression tests for bugs found in a code review. A test that starts with
// knownBug(t, N) guards issue #N, which is still open: it is skipped unless
// IMQL_KNOWN_BUGS=1 (and then fails). Remove the knownBug line with the fix.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
	knownBug(t, 11)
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
