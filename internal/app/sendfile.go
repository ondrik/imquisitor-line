package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/hkdf"
	"golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"github.com/beeper/line/pkg/line"
)

const (
	// MaxFileSize is the largest file SendFile accepts.
	MaxFileSize = 50 << 20
	// LINE's limits for pictures (the connector's lineMediaSizeLimits and
	// maxLineImagePixels); bigger pictures are sent as files.
	maxLineImageBytes  = 20 << 20
	maxLineImagePixels = 100_000_000
	// thumbnailMaxDim is the longest side of the preview of an encrypted picture.
	thumbnailMaxDim     = 1280
	defaultMediaFlowTTL = 6 * time.Hour
	maxFileNameLength   = 200
)

// obsUploadIdleTimeout aborts an OBS upload that has made no progress (sent
// no data, or got no response after sending it all) for this long.
var obsUploadIdleTimeout = time.Minute

// attachment is a file prepared for sending.
type attachment struct {
	contentType int // contentImage or contentFile
	name        string
	data        []byte
	// Pictures only:
	mime          string // image/jpeg, image/png or image/gif
	ext           string // jpg, png or gif
	animated      bool
	width, height int
}

// prepareAttachment decides how a file is sent, like the connector's
// prepareLineImage: JPEG, PNG and GIF pictures are sent as pictures, WebP
// pictures are converted to PNG or JPEG first, and everything else (other
// formats, videos, pictures LINE can't show) is sent as a file.
func prepareAttachment(name string, data []byte) *attachment {
	file := &attachment{contentType: contentFile, name: name, data: data}
	if len(data) > maxLineImageBytes {
		return file
	}
	img := &attachment{contentType: contentImage, name: name, data: data, mime: http.DetectContentType(data)}
	switch img.mime {
	case "image/jpeg", "image/png", "image/gif":
	case "image/webp":
		converted, mime, err := reencodeWebP(data)
		if err != nil || len(converted) > maxLineImageBytes {
			return file
		}
		img.data, img.mime = converted, mime
		img.name = replaceExtension(name, "."+strings.TrimPrefix(mime, "image/"))
	default:
		return file
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(img.data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxLineImagePixels/cfg.Height {
		return file
	}
	img.width, img.height = cfg.Width, cfg.Height
	img.ext = map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/gif": "gif"}[img.mime]
	if img.mime == "image/gif" {
		img.animated = gifAnimated(img.data)
	}
	if img.name == "" {
		img.name = "image." + img.ext
	}
	return img
}

// gifAnimated reports whether a GIF has more than one frame. It walks the
// block structure and counts image descriptors without decoding any pixels
// (gif.DecodeAll would decode every frame: a small GIF of many large uniform
// frames decodes to gigabytes). A malformed GIF counts as not animated.
func gifAnimated(data []byte) bool {
	if len(data) < 13 || (string(data[:6]) != "GIF87a" && string(data[:6]) != "GIF89a") {
		return false
	}
	pos := 13 // header (6) and logical screen descriptor (7)
	if flags := data[10]; flags&0x80 != 0 {
		pos += 3 << ((flags & 7) + 1) // global color table
	}
	// skipSubBlocks skips data sub-blocks up to the block terminator.
	skipSubBlocks := func() bool {
		for pos < len(data) {
			n := int(data[pos])
			pos += 1 + n
			if n == 0 {
				return true
			}
		}
		return false
	}
	frames := 0
	for pos < len(data) {
		switch data[pos] {
		case 0x21: // extension: introducer, label, sub-blocks
			pos += 2
			if !skipSubBlocks() {
				return false
			}
		case 0x2C: // image descriptor
			if pos+10 > len(data) {
				return false
			}
			flags := data[pos+9]
			pos += 10
			if flags&0x80 != 0 {
				pos += 3 << ((flags & 7) + 1) // local color table
			}
			pos++ // LZW minimum code size
			if !skipSubBlocks() {
				return false
			}
			if frames++; frames > 1 {
				return true
			}
		default: // trailer (0x3B) or garbage
			return false
		}
	}
	return false
}

// reencodeWebP converts a (still) WebP picture to PNG when it has
// transparency and to JPEG otherwise, as the connector's reencodeImage does.
func reencodeWebP(data []byte) ([]byte, string, error) {
	cfg, err := webp.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxLineImagePixels/cfg.Height {
		return nil, "", fmt.Errorf("image is %dx%d", cfg.Width, cfg.Height)
	}
	img, err := webp.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	if o, ok := img.(interface{ Opaque() bool }); ok && !o.Opaque() {
		err = png.Encode(&buf, img)
		return buf.Bytes(), "image/png", err
	}
	err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	return buf.Bytes(), "image/jpeg", err
}

func replaceExtension(name, ext string) string {
	if ext == ".jpeg" {
		ext = ".jpg"
	}
	if name == "" {
		return "image" + ext
	}
	return strings.TrimSuffix(name, path.Ext(name)) + ext
}

// cleanFileName keeps the base name of an uploaded file, without control
// characters, and limits its length.
func cleanFileName(name string) string {
	name = strings.ToValidUTF8(name, "")
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "." || name == ".." {
		name = ""
	}
	if utf8.RuneCountInString(name) > maxFileNameLength {
		ext := path.Ext(name)
		if utf8.RuneCountInString(ext) > 20 {
			ext = ""
		}
		name = string([]rune(name)[:maxFileNameLength-utf8.RuneCountInString(ext)]) + ext
	}
	return name
}

// encryptMedia encrypts media like the connector's encryptFileData: a random
// 32-byte key material, HKDF-SHA256(info "FileEncryption") giving
// encKey(32) | macKey(32) | nonce(12), AES-256-CTR, and HMAC-SHA256 over the
// ciphertext appended. It is the inverse of decryptMedia.
func encryptMedia(data []byte) (encrypted []byte, keyMaterialB64 string, err error) {
	km := make([]byte, 32)
	if _, err := rand.Read(km); err != nil {
		return nil, "", fmt.Errorf("generate key material: %w", err)
	}
	keyMaterialB64 = base64.StdEncoding.EncodeToString(km)
	encrypted, err = encryptMediaWithKey(data, keyMaterialB64)
	return encrypted, keyMaterialB64, err
}

// encryptMediaWithKey encrypts with given key material (the connector's
// encryptThumbnail uses the picture's key for its preview).
func encryptMediaWithKey(data []byte, keyMaterialB64 string) ([]byte, error) {
	km, err := base64.StdEncoding.DecodeString(keyMaterialB64)
	if err != nil {
		return nil, fmt.Errorf("key material: %w", err)
	}
	derived := make([]byte, 76)
	if _, err := io.ReadFull(hkdf.New(sha256.New, km, nil, []byte("FileEncryption")), derived); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(derived[:32])
	if err != nil {
		return nil, err
	}
	counter := make([]byte, 16)
	copy(counter, derived[64:76])
	out := make([]byte, len(data), len(data)+sha256.Size)
	cipher.NewCTR(block, counter).XORKeyStream(out, data)
	mac := hmac.New(sha256.New, derived[32:64])
	mac.Write(out)
	return mac.Sum(out), nil
}

// generateThumbnail returns a JPEG preview no bigger than thumbnailMaxDim,
// like the connector's generateThumbnail.
func generateThumbnail(data []byte) ([]byte, int, int, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, 0, 0, errors.New("empty image")
	}
	if w > thumbnailMaxDim || h > thumbnailMaxDim {
		if w > h {
			w, h = thumbnailMaxDim, max(1, h*thumbnailMaxDim/w)
		} else {
			w, h = max(1, w*thumbnailMaxDim/h), thumbnailMaxDim
		}
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)
		img = dst
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 60}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), w, h, nil
}

func wrapInZip(name string, data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, err := zw.Create(name)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// mediaUpload describes the encrypted upload of an attachment (zero for
// plain media, which is uploaded after sending).
type mediaUpload struct {
	oid         string
	sid         string // "emi" or "emf"
	keyMaterial string
	size        int // size of the encrypted data
	thumbW      int // set when a preview was made
	thumbH      int
}

// mediaMetadata builds the contentMetadata of a picture or file message, as
// the connector's HandleMatrixMessage does.
func mediaMetadata(att *attachment, up mediaUpload, plain bool) map[string]string {
	md := map[string]string{
		"FILE_NAME":   att.name,
		"FILE_SIZE":   strconv.Itoa(len(att.data)),
		"contentType": strconv.Itoa(att.contentType),
	}
	if att.contentType == contentImage {
		size := len(att.data)
		if !plain {
			size = up.size // the connector reports the encrypted size here
		}
		md["FILE_SIZE"] = strconv.Itoa(size)
		info := map[string]any{"category": "original", "fileSize": size, "extension": att.ext}
		if att.animated {
			info["animated"] = true
		}
		raw, _ := json.Marshal(info)
		md["MEDIA_CONTENT_INFO"] = string(raw)
		if up.thumbW > 0 && up.thumbH > 0 {
			raw, _ := json.Marshal(map[string]int{"width": up.thumbW, "height": up.thumbH})
			md["MEDIA_THUMB_INFO"] = string(raw)
		}
	}
	if !plain {
		md["OID"] = up.oid
		md["SID"] = up.sid
		md["ENC_KM"] = up.keyMaterial
	}
	return md
}

// mediaPayload is the E2EE payload of a picture or file message.
func mediaPayload(att *attachment, keyMaterial string) []byte {
	p := map[string]string{"keyMaterial": keyMaterial}
	if att.contentType == contentFile {
		p["fileName"] = att.name
	}
	raw, _ := json.Marshal(p)
	return raw
}

type mediaFlow struct {
	flows   map[string]int
	expires time.Time
}

// useE2EEMediaFlow asks LINE whether media of contentType in the chat is
// uploaded encrypted (flow 2) or plain, like the connector's
// shouldUseE2EEMediaFlow. It defaults to encrypted when LINE can't be asked.
func (a *App) useE2EEMediaFlow(ctx context.Context, chatID string, contentType int) bool {
	a.flowMu.Lock()
	cached, ok := a.mediaFlows[chatID]
	a.flowMu.Unlock()
	if !ok || time.Now().After(cached.expires) {
		resp, err := callResult(a, ctx, func(c *line.Client) (*line.MediaMessageFlowResponse, error) {
			return c.DetermineMediaMessageFlow(chatID)
		})
		if err != nil || resp == nil {
			if err != nil {
				a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to determine media flow, uploading encrypted")
			}
			return true
		}
		ttl := defaultMediaFlowTTL
		if ms, err := strconv.ParseInt(resp.CacheTTLMillis, 10, 64); err == nil && ms > 0 {
			ttl = time.Duration(ms) * time.Millisecond
		}
		cached = mediaFlow{flows: resp.FlowMap, expires: time.Now().Add(ttl)}
		a.flowMu.Lock()
		if a.mediaFlows == nil {
			a.mediaFlows = make(map[string]mediaFlow)
		}
		a.mediaFlows[chatID] = cached
		a.flowMu.Unlock()
	}
	flow, ok := cached.flows[strconv.Itoa(contentType)]
	return !ok || flow == 2
}

// uploadClient sets a timeout for OBS uploads (the library's OBS client has
// none and its upload calls take no context). It is reset by progress, not
// a total deadline: a 50 MB file on a slow uplink takes many minutes.
func uploadClient(c *line.Client) *line.Client {
	var base http.RoundTripper
	if c.OBSClient != nil {
		base = c.OBSClient.Transport
	}
	c.OBSClient = &http.Client{Transport: idleTimeoutTransport{base: base, idle: obsUploadIdleTimeout}}
	return c
}

var errUploadStalled = errors.New("upload made no progress")

// idleTimeoutTransport cancels a request when neither its body nor the
// response body has moved for idle (and while waiting for the response).
type idleTimeoutTransport struct {
	base http.RoundTripper // nil: http.DefaultTransport
	idle time.Duration
}

func (t idleTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(t.idle, func() {
		cancel(fmt.Errorf("%w for %s", errUploadStalled, t.idle))
	})
	touch := func() { timer.Reset(t.idle) }
	stop := func() { timer.Stop(); cancel(nil) }
	req = req.Clone(ctx)
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = progressReader{req.Body, touch}
		if getBody := req.GetBody; getBody != nil {
			req.GetBody = func() (io.ReadCloser, error) {
				b, err := getBody()
				if err != nil {
					return nil, err
				}
				return progressReader{b, touch}, nil
			}
		}
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		stop()
		if cause := context.Cause(ctx); errors.Is(cause, errUploadStalled) {
			err = fmt.Errorf("%w: %w", cause, err)
		}
		return nil, err
	}
	resp.Body = progressBody{progressReader{resp.Body, touch}, stop}
	return resp, nil
}

// progressReader calls touch after every read that returned data.
type progressReader struct {
	io.ReadCloser
	touch func()
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.touch()
	}
	return n, err
}

// progressBody stops the idle timer when the response body is closed.
type progressBody struct {
	progressReader
	stop func()
}

func (b progressBody) Close() error {
	err := b.progressReader.Close()
	b.stop()
	return err
}

// SendFile sends a picture or a file. Pictures LINE can show (see
// prepareAttachment) become picture messages; everything else, including
// videos, is sent as a file. Media is uploaded end-to-end encrypted when the
// chat uses Letter Sealing and LINE asks for the encrypted media flow, and
// plain (after sending the message) otherwise, mirroring the media paths of
// the connector's HandleMatrixMessage (without video, audio and stickers).
func (a *App) SendFile(ctx context.Context, chatID, name string, data []byte) (*Message, error) {
	if len(data) == 0 {
		return nil, errors.New("empty file")
	}
	if len(data) > MaxFileSize {
		return nil, fmt.Errorf("file is larger than %d MB", MaxFileSize>>20)
	}
	name = cleanFileName(name)
	o, err := a.prepareOutgoing(ctx, chatID)
	if err != nil {
		return nil, err
	}
	att := prepareAttachment(name, data)
	if att.name == "" {
		att.name = "file.bin"
	}
	if !o.plain && !a.useE2EEMediaFlow(ctx, chatID, att.contentType) {
		o.plain = true
	}

	var msg, sent *line.Message
	var payload []byte
	var now int64
	for attempt := 0; ; attempt++ {
		now = time.Now().UnixMilli()
		msg, payload, err = a.prepareMedia(ctx, o, att, now)
		if err != nil {
			return nil, err
		}
		sent, err = a.deliver(ctx, o, msg, payload)
		// LINE rejects some file types from the Chrome extension client; it
		// accepts them wrapped in a ZIP archive, as the extension does.
		if err != nil && attempt == 0 && att.contentType == contentFile &&
			strings.Contains(err.Error(), "Extension does not support file upload") {
			zipped, errZip := wrapInZip(att.name, att.data)
			if errZip != nil {
				return nil, fmt.Errorf("wrap file in zip: %w", errZip)
			}
			a.log.Info().Msg("LINE rejected the file type, retrying as a ZIP archive")
			att = &attachment{contentType: contentFile, name: att.name + ".zip", data: zipped}
			continue
		}
		break
	}
	if err != nil {
		return nil, fmt.Errorf("send failed: %w", err)
	}
	if o.plain {
		if sent == nil || sent.ID == "" {
			return nil, errors.New("LINE did not return a message ID; the attachment was not uploaded")
		}
		obsType := "file"
		if att.contentType == contentImage {
			obsType = "image"
		}
		if err := a.call(ctx, func(c *line.Client) error {
			return uploadClient(c).UploadOBSPlain(att.data, sent.ID, obsType)
		}); err != nil {
			// Don't leave the recipient a message whose content never
			// arrives: unsend it (even if the request was cancelled).
			uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			seq := a.nextReqSeq(false)
			if errUnsend := a.call(uctx, func(c *line.Client) error { return c.UnsendMessage(seq, sent.ID) }); errUnsend != nil {
				a.log.Warn().Str("error", sanitizeError(errUnsend)).Msg("Failed to unsend a message whose attachment failed to upload")
				return nil, fmt.Errorf("the message was sent, but the attachment failed to upload, and unsending the message failed; "+
					"the recipient sees an empty attachment: %w", err)
			}
			a.removeMessage(o.chatID, sent.ID, false)
			return nil, fmt.Errorf("the attachment failed to upload, so the message was unsent: %w", err)
		}
	}

	m := sentMessage(o, msg, sent, now)
	m.Placeholder = true
	if att.contentType == contentImage {
		m.Text = "[Image]"
		view := *msg
		view.ID = m.ID
		if info := a.mediaInfoFor(&view, string(payload)); info != nil {
			info.Width, info.Height = att.width, att.height
			m.Media = info
			// The UI can show the picture right away, without downloading it.
			a.media.store(m.ID, cachedMedia{data: att.data, mime: att.mime})
		}
	} else {
		m.Text = "[File: " + att.name + "]"
		view := *msg
		view.ID = m.ID
		if info := a.mediaInfoFor(&view, string(payload)); info != nil {
			info.Size = int64(len(att.data))
			m.Media = info
			// Saving your own file right away needs no download.
			a.media.store(m.ID, cachedMedia{data: att.data, mime: fileMime(info.Name)})
		}
	}
	a.recordSent(m)
	return &m, nil
}

// prepareMedia builds the LINE message for an attachment: for E2EE it
// encrypts and uploads the data (and a picture's preview) and encrypts the
// message payload; plain media is uploaded after sending.
func (a *App) prepareMedia(ctx context.Context, o *outgoing, att *attachment, now int64) (*line.Message, []byte, error) {
	msg := o.newMessage(att.contentType, now)
	if o.plain {
		var up mediaUpload
		if att.contentType == contentImage {
			// The connector announces the preview size but doesn't upload a
			// preview for plain pictures.
			if _, w, h, err := generateThumbnail(att.data); err == nil {
				up.thumbW, up.thumbH = w, h
			}
		}
		msg.ContentMetadata = mediaMetadata(att, up, true)
		return msg, nil, nil
	}

	encrypted, km, err := encryptMedia(att.data)
	if err != nil {
		return nil, nil, fmt.Errorf("encrypt %s: %w", kindName(att), err)
	}
	payload := mediaPayload(att, km)
	// Encrypt the message before uploading, so a group that turns out not to
	// be encrypted doesn't waste an upload.
	chunks, err := o.encrypt(att.contentType, payload)
	if err != nil && o.group && !isTerminalCryptoError(err) {
		if errFetch := a.fetchGroupKey(ctx, o.mgr, o.chatID, 0); errFetch == nil {
			chunks, err = o.encrypt(att.contentType, payload)
		}
		if err != nil && !isTerminalCryptoError(err) {
			// Like the connector: E2EE can't be set up for the group, so
			// send it plain.
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Group encryption failed, sending the attachment plain")
			a.markGroupNoE2EE(o.chatID)
			o.plain = true
			return a.prepareMedia(ctx, o, att, now)
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("encrypt failed: %w", err)
	}

	up := mediaUpload{sid: "emf", keyMaterial: km, size: len(encrypted)}
	if att.contentType == contentImage {
		up.sid = "emi"
	}
	up.oid, err = callResult(a, ctx, func(c *line.Client) (string, error) {
		return uploadClient(c).UploadOBSWithSID(encrypted, up.sid)
	})
	if err != nil {
		return nil, nil, fmt.Errorf("upload %s: %w", kindName(att), err)
	}
	if att.contentType == contentImage {
		if err := a.uploadPreview(ctx, att, &up); err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to upload picture preview, sending without it")
			up.thumbW, up.thumbH = 0, 0
		}
	}
	msg.ContentMetadata = mediaMetadata(att, up, false)
	setChunks(msg, chunks)
	return msg, payload, nil
}

// uploadPreview uploads the encrypted preview of a picture to
// <OID>__ud-preview, where LINE apps (and Media) look for it.
func (a *App) uploadPreview(ctx context.Context, att *attachment, up *mediaUpload) error {
	thumb, w, h, err := generateThumbnail(att.data)
	if err != nil {
		return err
	}
	enc, err := encryptMediaWithKey(thumb, up.keyMaterial)
	if err != nil {
		return err
	}
	if err := a.call(ctx, func(c *line.Client) error {
		return uploadClient(c).UploadOBSWithOIDAndSID(enc, up.oid+"__ud-preview", up.sid)
	}); err != nil {
		return err
	}
	up.thumbW, up.thumbH = w, h
	return nil
}

func kindName(att *attachment) string {
	if att.contentType == contentImage {
		return "picture"
	}
	return "file"
}
