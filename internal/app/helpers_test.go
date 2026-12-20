package app

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

// knownBug skips a regression test for a bug that is still open, unless
// IMQL_KNOWN_BUGS=1. When the bug is fixed, delete the knownBug line and the
// test becomes a normal regression test.
func knownBug(t testing.TB, issue int) {
	t.Helper()
	if os.Getenv("IMQL_KNOWN_BUGS") != "1" {
		t.Skipf("known bug #%d: https://github.com/ondrik/imquisitor-line/issues/%d (set IMQL_KNOWN_BUGS=1 to run)", issue, issue)
	}
}

// fakeLINE answers LINE RPCs by method name (the last URL path element).
// A handler gets the raw JSON request body and returns the "data" value; a
// raw handler builds the whole response.
type fakeLINE struct {
	mu       sync.Mutex
	handlers map[string]func(body []byte) any
	raw      map[string]func(r *http.Request) *http.Response
}

func (f *fakeLINE) RoundTrip(r *http.Request) (*http.Response, error) {
	method := path.Base(r.URL.Path)
	f.mu.Lock()
	h := f.handlers[method]
	raw := f.raw[method]
	f.mu.Unlock()
	if raw != nil {
		return raw(r), nil
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	var data any = map[string]any{}
	if h != nil {
		data = h(body)
	}
	out, _ := json.Marshal(map[string]any{"code": 0, "data": data})
	return jsonResp(r, 200, string(out)), nil
}

func jsonResp(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

// installFakeLINE makes every client the app creates talk to f.
func installFakeLINE(t *testing.T, f *fakeLINE) {
	t.Helper()
	orig := newClient
	newClient = func(token string) *line.Client {
		c := line.NewClient(token)
		c.HTTPClient = &http.Client{Transport: f}
		return c
	}
	t.Cleanup(func() { newClient = orig })
}

// newLoggedInApp is newReactionTestApp logged in as uSelf with a token.
func newLoggedInApp(t *testing.T) *App {
	a := newReactionTestApp(t)
	a.mu.Lock()
	a.sess = &store.Session{Mid: "uSelf", AccessToken: "tok", NoE2EE: true}
	a.mu.Unlock()
	return a
}

// lineText is a plain text message with ID id, sent and delivered at ms.
func lineText(id, from, to string, ms int64) line.Message {
	ts := json.Number(strconv.FormatInt(ms, 10))
	return line.Message{ID: id, From: from, To: to, ContentType: contentText, Text: "hi " + id, CreatedTime: ts, DeliveredTime: ts}
}

// recvOp is the operation for receiving lineText(id, from, "uSelf", ms).
func recvOp(id, from string, ms int64) line.Operation {
	m := lineText(id, from, "uSelf", ms)
	return line.Operation{Type: opReceiveMessage, Message: &m}
}

func chatByID(a *App, id string) *Chat {
	for _, c := range a.Chats() {
		if c.ID == id {
			return &c
		}
	}
	return nil
}
