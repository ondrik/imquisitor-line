package app

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"strings"
	"testing"

	"golang.org/x/crypto/hkdf"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		img.Set(x, 0, color.RGBA{R: 255, A: 255})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func gifBytes(t *testing.T, frames int) []byte {
	t.Helper()
	g := &gif.GIF{}
	for range frames {
		g.Image = append(g.Image, image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White}))
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// 4x3 lossless WebP pictures, opaque and translucent.
var (
	opaqueWebP      = mustHex("524946461e000000574542505650384c110000002f038000000750852257a1ff8188e87f0000")
	translucentWebP = mustHex("524946461e000000574542505650384c110000002f038000100750852257a1648188e87f0000")
)

func TestEncryptMediaRoundTrip(t *testing.T) {
	for _, plain := range [][]byte{{}, []byte("x"), bytes.Repeat([]byte("LINE media "), 10000)} {
		enc, km, err := encryptMedia(plain)
		if err != nil {
			t.Fatal(err)
		}
		if len(enc) != len(plain)+32 {
			t.Fatalf("encrypted %d bytes to %d", len(plain), len(enc))
		}
		if len(plain) > 16 && bytes.Contains(enc, plain[:16]) {
			t.Error("data not encrypted")
		}
		got, err := decryptMedia(enc, km)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("round trip of %d bytes failed: %v", len(plain), err)
		}
		// The trailer is HMAC-SHA256(macKey, ciphertext), as LINE checks.
		raw, _ := base64.StdEncoding.DecodeString(km)
		if len(raw) != 32 {
			t.Fatalf("key material is %d bytes", len(raw))
		}
		derived := make([]byte, 76)
		_, _ = io.ReadFull(hkdf.New(sha256.New, raw, nil, []byte("FileEncryption")), derived)
		mac := hmac.New(sha256.New, derived[32:64])
		mac.Write(enc[:len(plain)])
		if !hmac.Equal(mac.Sum(nil), enc[len(plain):]) {
			t.Error("wrong HMAC")
		}
	}
	_, km1, _ := encryptMedia([]byte("a"))
	_, km2, _ := encryptMedia([]byte("a"))
	if km1 == km2 {
		t.Error("key material is not random")
	}
}

func TestPrepareAttachment(t *testing.T) {
	att := prepareAttachment("photo.png", pngBytes(t, 30, 20))
	if att.contentType != contentImage || att.ext != "png" || att.mime != "image/png" || att.width != 30 || att.height != 20 || att.name != "photo.png" {
		t.Errorf("png = %+v", att)
	}
	if att := prepareAttachment("", jpegBytes(t, 8, 8)); att.contentType != contentImage || att.ext != "jpg" || att.name != "image.jpg" {
		t.Errorf("jpeg = %+v", att)
	}
	if att := prepareAttachment("a.gif", gifBytes(t, 1)); att.contentType != contentImage || att.ext != "gif" || att.animated {
		t.Errorf("still gif = %+v", att)
	}
	if att := prepareAttachment("a.gif", gifBytes(t, 3)); att.contentType != contentImage || !att.animated {
		t.Errorf("animated gif = %+v", att)
	}
	att = prepareAttachment("sticker.webp", opaqueWebP)
	if att.contentType != contentImage || att.mime != "image/jpeg" || att.name != "sticker.jpg" || att.width != 4 || att.height != 3 {
		t.Errorf("opaque webp = %+v", att)
	}
	att = prepareAttachment("sticker.webp", translucentWebP)
	if att.contentType != contentImage || att.mime != "image/png" || att.name != "sticker.png" {
		t.Errorf("translucent webp = %+v", att)
	}
	for name, data := range map[string][]byte{
		"notes.txt":   []byte("hello"),
		"doc.pdf":     []byte("%PDF-1.7\n..."),
		"clip.mp4":    append([]byte("\x00\x00\x00\x18ftypmp42"), make([]byte, 64)...),
		"broken.webp": []byte("RIFF\x10\x00\x00\x00WEBPVP8 junk"),
		"huge.png":    append(pngBytes(t, 2, 2), make([]byte, maxLineImageBytes)...),
	} {
		att := prepareAttachment(name, data)
		if att.contentType != contentFile || att.name != name || !bytes.Equal(att.data, data) {
			t.Errorf("%s: sent as %d %q", name, att.contentType, att.name)
		}
	}
}

func TestCleanFileName(t *testing.T) {
	for in, want := range map[string]string{
		"report.pdf":                      "report.pdf",
		`C:\Users\x\photo.jpg`:            "photo.jpg",
		"../../etc/passwd":                "passwd",
		"a\x00b\nc.txt":                   "abc.txt",
		"..":                              "",
		"  spaced.txt ":                   "spaced.txt",
		strings.Repeat("é", 300):          strings.Repeat("é", maxFileNameLength),
		strings.Repeat("x", 300) + ".tar": strings.Repeat("x", maxFileNameLength-4) + ".tar",
	} {
		if got := cleanFileName(in); got != want {
			t.Errorf("cleanFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMediaMetadata(t *testing.T) {
	img := &attachment{contentType: contentImage, name: "a.gif", data: make([]byte, 100), ext: "gif", animated: true}
	up := mediaUpload{oid: "OID1", sid: "emi", keyMaterial: "KM", size: 132, thumbW: 640, thumbH: 480}
	md := mediaMetadata(img, up, false)
	want := map[string]string{
		"FILE_NAME": "a.gif", "FILE_SIZE": "132", "contentType": "1", "OID": "OID1", "SID": "emi", "ENC_KM": "KM",
		"MEDIA_THUMB_INFO": `{"height":480,"width":640}`,
	}
	for k, v := range want {
		if md[k] != v {
			t.Errorf("E2EE image %s = %q, want %q", k, md[k], v)
		}
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(md["MEDIA_CONTENT_INFO"]), &info); err != nil ||
		info["category"] != "original" || info["extension"] != "gif" || info["fileSize"] != float64(132) || info["animated"] != true {
		t.Errorf("MEDIA_CONTENT_INFO = %s", md["MEDIA_CONTENT_INFO"])
	}
	if imageMimeFromMetadata(md) != "image/gif" {
		t.Error("receive side doesn't read the extension back")
	}

	md = mediaMetadata(img, mediaUpload{}, true)
	if md["FILE_SIZE"] != "100" || md["OID"] != "" || md["SID"] != "" || md["ENC_KM"] != "" || md["MEDIA_THUMB_INFO"] != "" {
		t.Errorf("plain image = %v", md)
	}
	if _, ok := md["OID"]; ok {
		t.Error("plain image has OID")
	}

	file := &attachment{contentType: contentFile, name: "doc.pdf", data: make([]byte, 100)}
	md = mediaMetadata(file, mediaUpload{oid: "OID2", sid: "emf", keyMaterial: "KM", size: 132}, false)
	want = map[string]string{"FILE_NAME": "doc.pdf", "FILE_SIZE": "100", "contentType": "14", "OID": "OID2", "SID": "emf", "ENC_KM": "KM"}
	if len(md) != len(want) {
		t.Errorf("E2EE file = %v", md)
	}
	for k, v := range want {
		if md[k] != v {
			t.Errorf("E2EE file %s = %q, want %q", k, md[k], v)
		}
	}
	md = mediaMetadata(file, mediaUpload{}, true)
	if len(md) != 3 || md["FILE_NAME"] != "doc.pdf" || md["FILE_SIZE"] != "100" || md["contentType"] != "14" {
		t.Errorf("plain file = %v", md)
	}

	if got := string(mediaPayload(img, "KM")); got != `{"keyMaterial":"KM"}` {
		t.Errorf("image payload = %s", got)
	}
	if got := string(mediaPayload(file, "KM")); got != `{"fileName":"doc.pdf","keyMaterial":"KM"}` {
		t.Errorf("file payload = %s", got)
	}
	// The receive side finds the key in what is sent.
	if keys, enc, err := mediaKeys(string(mediaPayload(img, "KM")), mediaMetadata(img, up, false)); err != nil || !enc || len(keys) != 1 || keys[0] != "KM" {
		t.Errorf("mediaKeys = %v %v %v", keys, enc, err)
	}
}

func TestPrepareMediaPlain(t *testing.T) {
	a := &App{}
	o := &outgoing{chatID: "u1", self: "uSelf", plain: true}
	att := prepareAttachment("p.png", pngBytes(t, 2000, 1000))
	msg, payload, err := a.prepareMedia(t.Context(), o, att, 1234)
	if err != nil || payload != nil {
		t.Fatal(err, payload)
	}
	if msg.ContentType != contentImage || !msg.HasContent || msg.To != "u1" || msg.From != "uSelf" || len(msg.Chunks) != 0 ||
		msg.ContentMetadata["MEDIA_THUMB_INFO"] != `{"height":640,"width":1280}` || msg.ContentMetadata["e2eeVersion"] != "" {
		t.Errorf("plain picture message = %+v", msg)
	}
}

func TestGenerateThumbnail(t *testing.T) {
	thumb, w, h, err := generateThumbnail(pngBytes(t, 1000, 3000))
	if err != nil || w != 426 || h != 1280 {
		t.Fatalf("thumbnail %dx%d, %v", w, h, err)
	}
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(thumb)); err != nil || format != "jpeg" || cfg.Width != w || cfg.Height != h {
		t.Errorf("thumbnail is %s %+v %v", format, cfg, err)
	}
	if _, w, h, _ := generateThumbnail(pngBytes(t, 30, 20)); w != 30 || h != 20 {
		t.Errorf("small picture scaled to %dx%d", w, h)
	}
}

func TestWrapInZip(t *testing.T) {
	z, err := wrapInZip("a.exe", []byte("MZ"))
	if err != nil || !bytes.HasPrefix(z, []byte("PK\x03\x04")) {
		t.Fatalf("zip = %q, %v", z, err)
	}
}
