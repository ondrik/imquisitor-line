package app

// Regression tests for the media, upload and link-image bugs found in a code
// review (see regression_test.go for the conventions).

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/hkdf"

	"github.com/beeper/line/pkg/line"
)

func hkdfReader(km []byte) io.Reader {
	return hkdf.New(sha256.New, km, nil, []byte("FileEncryption"))
}

// obsFake answers OBS object_info and downloads (body returns the object for
// a request) and passes every other request on to the fake LINE RPCs.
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
		return &http.Response{StatusCode: 200, Header: http.Header{},
			Body: io.NopCloser(o.body(r)), Request: r}, nil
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
