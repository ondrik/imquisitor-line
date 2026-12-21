package app

// Regression tests for the media, upload and link-image bugs found in a code
// review (see regression_test.go for the conventions).

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"

	"github.com/beeper/line/pkg/line"
)

func hkdfReader(km []byte) io.Reader {
	return hkdf.New(sha256.New, km, nil, []byte("FileEncryption"))
}

// obsFake answers OBS object_info, downloads and uploads (body returns the
// object for a request, nil for a server error) and passes every other request on to the fake LINE RPCs.
type obsFake struct {
	rpc       *fakeLINE
	body      func(r *http.Request) io.Reader
	downloads *atomic.Int32
}

func (o obsFake) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/object_info.obs") {
		return jsonResp(r, 200, `{"status":"exist"}`), nil
	}
	if strings.Contains(r.URL.Path, "/r/") {
		o.downloads.Add(1)
		body := o.body(r)
		if body == nil {
			return jsonResp(r, 500, `{}`), nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{},
			Body: io.NopCloser(body), Request: r}, nil
	}
	return o.rpc.RoundTrip(r)
}

// installOBSFake makes every client the app creates talk to f for RPCs and
// serve OBS objects from body. It returns the download counter.
func installOBSFake(t *testing.T, f *fakeLINE, body func(r *http.Request) io.Reader) *atomic.Int32 {
	t.Helper()
	if f.handlers == nil {
		f.handlers = map[string]func([]byte) any{}
	}
	if f.handlers["acquireEncryptedAccessToken"] == nil {
		f.handlers["acquireEncryptedAccessToken"] = func([]byte) any { return "3600\x1eobstok" }
	}
	var n atomic.Int32
	tr := obsFake{f, body, &n}
	orig := newClient
	newClient = func(token string) *line.Client {
		c := line.NewClient(token)
		c.HTTPClient = &http.Client{Transport: tr}
		c.OBSClient = &http.Client{Transport: tr}
		return c
	}
	t.Cleanup(func() { newClient = orig })
	return &n
}

// #61: a wrong key or tampered data must fail the HMAC check, so Media()
// falls back to the next candidate key instead of serving garbage.
func TestDecryptMediaRejectsWrongKeyAndTamper(t *testing.T) {
	plain := []byte("\x89PNG\r\n\x1a\n-picture-bytes")
	keyA := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'A'}, 32))
	keyB := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'B'}, 32))
	enc, err := encryptMediaWithKey(plain, keyB)
	if err != nil {
		t.Fatal(err)
	}
	// Wrong key must fail so Media() falls back to the next candidate key.
	if out, err := decryptMedia(enc, keyA); err == nil {
		t.Errorf("wrong key accepted, got %q", out)
	}
	// Tampered ciphertext must fail the HMAC check.
	bad := append([]byte(nil), enc...)
	bad[0] ^= 0xff
	if out, err := decryptMedia(bad, keyB); err == nil {
		t.Errorf("tampered ciphertext accepted, got %q", out)
	}
}

// #61: when the body's keyMaterial is wrong and ENC_KM is right, Media()
// must use ENC_KM; a video whose HMAC covers its chunk hashes (as the
// connector's encryptVideoData makes it) must still be accepted.
func TestMediaFallsBackToMetadataKey(t *testing.T) {
	plain := []byte("\x89PNG\r\n\x1a\n-picture-bytes")
	good := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'G'}, 32))
	bad := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'X'}, 32))
	enc, err := encryptMediaWithKey(plain, good)
	if err != nil {
		t.Fatal(err)
	}
	installOBSFake(t, &fakeLINE{}, func(*http.Request) io.Reader { return bytes.NewReader(enc) })
	a := newLoggedInApp(t)
	msg := &line.Message{ID: "601", ContentType: contentImage, ContentMetadata: map[string]string{"OID": "oid601", "ENC_KM": good}}
	if a.mediaInfoFor(msg, `{"keyMaterial":"`+bad+`"}`) == nil {
		t.Fatal("no media info")
	}
	got, _, err := a.Media(t.Context(), "601", false)
	if err != nil || !bytes.Equal(got, plain) {
		t.Errorf("Media = %q, %v; want the picture decrypted with ENC_KM", got, err)
	}
}

func TestDecryptMediaAcceptsVideoChunkMAC(t *testing.T) {
	km := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'V'}, 32))
	plain := bytes.Repeat([]byte("video "), 100000) // several 128 KB chunks
	enc, err := encryptMediaWithKey(plain, km)
	if err != nil {
		t.Fatal(err)
	}
	// Replace the MAC by the video one: HMAC over the chunks' SHA-256.
	body := enc[:len(plain)]
	raw, _ := base64.StdEncoding.DecodeString(km)
	derived := make([]byte, 76)
	io.ReadFull(hkdfReader(raw), derived)
	mac := hmac.New(sha256.New, derived[32:64])
	for i := 0; i < len(body); i += 128 << 10 {
		h := sha256.Sum256(body[i:min(i+128<<10, len(body))])
		mac.Write(h[:])
	}
	video := append(append([]byte(nil), body...), mac.Sum(nil)...)
	if got, err := decryptMedia(video, km); err != nil || !bytes.Equal(got, plain) {
		t.Errorf("video with chunk-hash MAC: err %v", err)
	}
}

// #47: a small GIF made of many large, uniform frames must not make
// prepareAttachment allocate gigabytes just to learn that it is animated.
func TestPrepareAttachmentGIFBomb(t *testing.T) {
	const side, frames = 8000, 30 // 64 MP per frame: passes the 100 MP check
	pal := color.Palette{color.Black, color.White}
	frame := image.NewPaletted(image.Rect(0, 0, side, side), pal) // all zeros
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{frame}, Delay: []int{10},
		Config: image.Config{ColorModel: pal, Width: side, Height: side}}); err != nil {
		t.Fatal(err)
	}
	// Repeat the frame (graphic control extension and image) instead of
	// encoding it 30 times: header, screen descriptor, 2-color table = 19 bytes.
	one := buf.Bytes()
	data := append([]byte(nil), one[:19]...)
	for range frames {
		data = append(data, one[19:len(one)-1]...)
	}
	data = append(data, 0x3B)
	frame, buf = nil, bytes.Buffer{}
	runtime.GC()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	att := prepareAttachment("bomb.gif", data)
	runtime.ReadMemStats(&after)

	allocated := (after.TotalAlloc - before.TotalAlloc) >> 20
	t.Logf("GIF size %d KB, sent as image=%v animated=%v, allocated %d MB",
		len(data)>>10, att.contentType == contentImage, att.animated, allocated)
	if allocated > 256 {
		t.Fatalf("prepareAttachment allocated %d MB for a %d KB GIF", allocated, len(data)>>10)
	}
	if !att.animated {
		t.Error("a 30-frame GIF is not marked animated")
	}
}

func TestGIFAnimated(t *testing.T) {
	pal := color.Palette{color.Black, color.White}
	enc := func(frames int, local bool) []byte {
		g := &gif.GIF{}
		for range frames {
			img := image.NewPaletted(image.Rect(0, 0, 3, 2), pal)
			img.Pix[1] = 1
			g.Image = append(g.Image, img)
			g.Delay = append(g.Delay, 5)
		}
		if !local {
			g.Config = image.Config{ColorModel: pal, Width: 3, Height: 2}
		}
		var buf bytes.Buffer
		if err := gif.EncodeAll(&buf, g); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for _, c := range []struct {
		name string
		data []byte
		want bool
	}{
		{"one frame", enc(1, false), false},
		{"two frames", enc(2, false), true},
		{"local palettes", enc(3, true), true},
		{"not a GIF", []byte("\x89PNG\r\n\x1a\n"), false},
		{"truncated", enc(2, false)[:20], false},
	} {
		if got := gifAnimated(c.data); got != c.want {
			t.Errorf("%s: gifAnimated = %v, want %v", c.name, got, c.want)
		}
	}
}

// #59: the OBS access token is valid for an hour; five downloads must not
// ask LINE for it five times.
func TestOBSTokenReusedAcrossDownloads(t *testing.T) {
	var tokens atomic.Int32
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"acquireEncryptedAccessToken": func([]byte) any { tokens.Add(1); return "3600\x1eobstok" },
	}}
	installOBSFake(t, f, func(*http.Request) io.Reader { return strings.NewReader("\x89PNG\r\n\x1a\n....") })
	a := newLoggedInApp(t)
	for _, id := range []string{"501", "502", "503", "504", "505"} {
		msg := &line.Message{ID: id, ContentType: contentImage, ContentMetadata: map[string]string{}}
		if a.mediaInfoFor(msg, "") == nil {
			t.Fatal("no media info")
		}
		if _, _, err := a.Media(t.Context(), id, false); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if n := tokens.Load(); n != 1 {
		t.Fatalf("5 picture downloads made %d acquireEncryptedAccessToken RPCs, want 1 (token is valid for an hour)", n)
	}
	// A new access token (refresh, new login) needs a new OBS token.
	a.mu.Lock()
	a.sess.AccessToken = "tok2"
	a.mu.Unlock()
	msg := &line.Message{ID: "506", ContentType: contentImage, ContentMetadata: map[string]string{}}
	a.mediaInfoFor(msg, "")
	if _, _, err := a.Media(t.Context(), "506", false); err != nil {
		t.Fatal(err)
	}
	if n := tokens.Load(); n != 2 {
		t.Errorf("after the access token changed: %d token RPCs, want 2", n)
	}
}

// countingZeros reads size zero bytes and counts what was read.
type countingZeros struct {
	left int64
	read *atomic.Int64
}

func (z *countingZeros) Read(p []byte) (int, error) {
	if z.left <= 0 {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), z.left)]
	clear(p)
	z.left -= int64(len(p))
	z.read.Add(int64(len(p)))
	return len(p), nil
}

// setupBigVideo registers video 777 (announcing announced bytes, if > 0)
// whose download is size bytes long.
func setupBigVideo(t *testing.T, size, announced int64) (*App, *atomic.Int32, *atomic.Int64) {
	var read atomic.Int64
	n := installOBSFake(t, &fakeLINE{}, func(*http.Request) io.Reader { return &countingZeros{size, &read} })
	a := newLoggedInApp(t)
	md := map[string]string{}
	if announced > 0 {
		md["FILE_SIZE"] = strconv.FormatInt(announced, 10)
	}
	a.mediaInfoFor(&line.Message{ID: "777", ContentType: contentVideo, ContentMetadata: md}, "")
	return a, n, &read
}

// #60: a 300 MB video is over the 100 MB limit: it is refused without reading
// the whole body, both when its size is announced and when it isn't.
func TestOversizedMediaReadFully(t *testing.T) {
	for _, announced := range []int64{300 << 20, 0} {
		a, _, read := setupBigVideo(t, 300<<20, announced)
		_, _, err := a.Media(t.Context(), "777", false)
		t.Logf("announced %d: err=%v, bytes read=%d MB", announced, err, read.Load()>>20)
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("announced %d: expected too-large error, got %v", announced, err)
		}
		if read.Load() > 101<<20 {
			t.Errorf("announced %d: read %d MB before rejecting a file over the 100 MB limit", announced, read.Load()>>20)
		}
	}
}

// #60: a 60 MB video is allowed, but <video> fetches it with several Range
// requests; each must not download it from LINE again.
func TestMidSizeVideoRedownloadedPerRequest(t *testing.T) {
	a, n, _ := setupBigVideo(t, 60<<20, 60<<20)
	for range 3 {
		if _, _, err := a.Media(t.Context(), "777", false); err != nil {
			t.Fatal(err)
		}
	}
	if n.Load() != 1 {
		t.Errorf("3 Media calls for the same 60 MB video made %d full downloads, want 1", n.Load())
	}
}

// #60: concurrent requests for the same media share one download, and a
// request that gives up doesn't cancel it for the others.
func TestConcurrentMediaRequestsShareDownload(t *testing.T) {
	release := make(chan struct{})
	n := installOBSFake(t, &fakeLINE{}, func(*http.Request) io.Reader {
		<-release
		return strings.NewReader("\x89PNG\r\n\x1a\n....")
	})
	a := newLoggedInApp(t)
	a.mediaInfoFor(&line.Message{ID: "801", ContentType: contentImage, ContentMetadata: map[string]string{}}, "")

	gone, cancel := context.WithCancel(t.Context())
	errs := make(chan error, 4)
	for i := range 4 {
		ctx := t.Context()
		if i == 0 {
			ctx = gone
		}
		go func() { _, _, err := a.Media(ctx, "801", false); errs <- err }()
	}
	waitFor(t, func() bool {
		a.media.mu.Lock()
		defer a.media.mu.Unlock()
		f := a.media.flights["801"]
		return f != nil && f.waiters == 4
	})
	cancel()
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Errorf("the request that gave up: %v", err)
	}
	close(release)
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if n.Load() != 1 {
		t.Errorf("4 concurrent requests made %d downloads, want 1", n.Load())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

// #58: the media of a loaded chat, which Messages() serves from memory
// without registering it again, must stay downloadable after
// maxMediaRefs newer media messages were seen elsewhere.
func TestMediaOfCachedChatSurvivesRefEviction(t *testing.T) {
	a := newReactionTestApp(t)
	sticker := func(id string) *line.Message {
		return &line.Message{ID: id, ContentType: contentSticker,
			ContentMetadata: map[string]string{"STKPKGID": "1", "STKID": "123", "STKVER": "1"}}
	}
	// Chat c1 is loaded once; its messages stay in chat.messages and
	// Messages() keeps serving them from there. A1's picture is cached, A2's
	// isn't (yet, or not any more).
	for _, id := range []string{"A1", "A2"} {
		info := a.mediaInfoFor(sticker(id), "")
		a.chats["c1"].messages = append(a.chats["c1"].messages, Message{ID: id, ChatID: "c1", Media: info})
	}
	a.media.store("A1", cachedMedia{data: []byte("png"), mime: "image/png"})

	// Later media traffic in other chats (history pages, live messages).
	for i := range maxMediaRefs {
		a.mediaInfoFor(sticker(strconv.Itoa(i)), "")
	}

	msgs, _ := a.Messages(t.Context(), "c1")
	if msgs[len(msgs)-1].Media == nil {
		t.Fatal("setup: message lost its media info")
	}
	if _, _, err := a.Media(t.Context(), "A1", false); err != nil {
		t.Errorf("Media(A1) for a message still shown in chat c1: %v (its bytes are still cached)", err)
	}
	if a.media.ref("A2") == nil {
		t.Error("the media ref of A2, still shown in chat c1, was evicted")
	}
	a.media.mu.Lock()
	n := len(a.media.refs)
	a.media.mu.Unlock()
	if n > maxMediaRefs {
		t.Errorf("%d media refs kept, want at most %d", n, maxMediaRefs)
	}
}

// throttled is a fake network that accepts a request body at a steady rate
// (chunk bytes every tick) and answers 200 once the whole body has arrived.
// With stallAfter > 0 it stops reading after that many bytes.
type throttled struct {
	chunk      int
	tick       time.Duration
	stallAfter int
}

func (th throttled) RoundTrip(req *http.Request) (*http.Response, error) {
	buf := make([]byte, th.chunk)
	read := 0
	for {
		if th.stallAfter > 0 && read >= th.stallAfter {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(th.tick):
		}
		n, err := io.ReadFull(req.Body, buf)
		read += n
		if err != nil {
			break
		}
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
}

func setUploadIdleTimeout(t *testing.T, d time.Duration) {
	old := obsUploadIdleTimeout
	obsUploadIdleTimeout = d
	t.Cleanup(func() { obsUploadIdleTimeout = old })
}

// #62: an upload that keeps making progress must not be cut off by a total
// deadline (a 50 MB file on a 1 Mbit/s uplink takes 7 minutes; here time is
// scaled down: a 200 ms idle timeout and a 1.2 s upload).
func TestOBSUploadOnSlowUplink(t *testing.T) {
	setUploadIdleTimeout(t, 200*time.Millisecond)
	old := http.DefaultTransport
	http.DefaultTransport = throttled{chunk: 1000, tick: 20 * time.Millisecond}
	t.Cleanup(func() { http.DefaultTransport = old })

	c := uploadClient(line.NewClient("")).OBSClient
	start := time.Now()
	resp, err := c.Post("https://obs.line-apps.com/r/talk/m/1", "application/octet-stream",
		bytes.NewReader(make([]byte, 60_000)))
	if err != nil {
		t.Fatalf("upload failed after %s although bytes kept flowing: %v", time.Since(start).Round(time.Millisecond), err)
	}
	resp.Body.Close()
}

// #62: an upload that stops making progress is aborted.
func TestOBSUploadStalled(t *testing.T) {
	setUploadIdleTimeout(t, 200*time.Millisecond)
	c := line.NewClient("")
	c.OBSClient = &http.Client{Transport: throttled{chunk: 1000, tick: time.Millisecond, stallAfter: 5000}}
	start := time.Now()
	_, err := uploadClient(c).OBSClient.Post("https://obs.line-apps.com/r/talk/m/1", "application/octet-stream",
		bytes.NewReader(make([]byte, 60_000)))
	if !errors.Is(err, errUploadStalled) {
		t.Fatalf("stalled upload: err = %v, want %v", err, errUploadStalled)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stalled upload aborted after %s", d)
	}
}

// #62: when the upload of a plain attachment fails after its message was
// sent, the message is unsent, so the recipient isn't left with an empty
// attachment.
func TestFailedPlainUploadUnsendsMessage(t *testing.T) {
	var unsent atomic.Value
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"sendMessage": func([]byte) any { return map[string]any{"id": "555", "createdTime": 1766230000000} },
		"unsendMessage": func(body []byte) any {
			unsent.Store(string(body))
			return map[string]any{}
		},
	}}
	installOBSFake(t, f, func(*http.Request) io.Reader { return nil }) // OBS fails
	a := newLoggedInApp(t)
	_, err := a.SendFile(t.Context(), "c1", "notes.txt", []byte("hello"))
	if err == nil {
		t.Fatal("SendFile succeeded although the upload failed")
	}
	if b, _ := unsent.Load().(string); !strings.Contains(b, `"555"`) {
		t.Errorf("message 555 was not unsent after its upload failed (err %v)", err)
	}
	if !strings.Contains(err.Error(), "unsent") {
		t.Errorf("error doesn't tell the message was unsent: %v", err)
	}
}

// #63: a link-preview picture on a LINE host that redirects to a local
// address must not make the helper fetch that local address.
func TestLinkImageDoesNotFollowRedirectOffLINE(t *testing.T) {
	var hits atomic.Int32
	// Stands in for a service on the user's machine / LAN.
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("\x89PNG\r\n\x1a\n")) // sniffs as image/png
	}))
	defer local.Close()
	// Stands in for a LINE CDN host: /ok redirects to another LINE host,
	// /evil is an open redirect to the local service.
	lineSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/evil":
			http.Redirect(w, r, local.URL+"/admin", http.StatusFound)
		case "/ok":
			http.Redirect(w, r, "https://profile.line-scdn.net/pic", http.StatusFound)
		default:
			w.Write([]byte("\x89PNG\r\n\x1a\nline"))
		}
	}))
	defer lineSrv.Close()

	// Route LINE's hosts to the fake LINE server.
	tr := lineSrv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com" // httptest cert is for example.com
	lineAddr := lineSrv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "obs.line-scdn.net:443" || addr == "profile.line-scdn.net:443" {
			addr = lineAddr
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	a := &App{media: newMediaStore(), http: &http.Client{Timeout: 20 * time.Second}}
	a.http.Transport = tr // keep the app's client (and its redirect policy) as is

	_, _, err := a.LinkImage(context.Background(), "https://obs.line-scdn.net/evil")
	t.Logf("err=%v", err)
	if n := hits.Load(); n != 0 {
		t.Fatalf("LinkImage followed a redirect to %s (local server hit %d times, err=%v)", local.URL, n, err)
	}
	if err == nil {
		t.Error("LinkImage returned no error for a redirect off LINE's hosts")
	}
	// Redirects between LINE's hosts still work.
	if data, _, err := a.LinkImage(context.Background(), "https://obs.line-scdn.net/ok"); err != nil || !bytes.HasSuffix(data, []byte("line")) {
		t.Errorf("redirect within LINE's hosts: %q, %v", data, err)
	}
}

// #64: HasChat is the cheap existence check the server uses per request.
func TestHasChat(t *testing.T) {
	a := newReactionTestApp(t)
	if !a.HasChat("c1") || a.HasChat("nope") {
		t.Errorf("HasChat(c1) = %v, HasChat(nope) = %v", a.HasChat("c1"), a.HasChat("nope"))
	}
}
