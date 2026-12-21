package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/crypto/hkdf"

	"github.com/beeper/line/pkg/line"
)

const (
	maxMediaRefs       = 5000
	maxMediaCacheBytes = 200 << 20
	maxMediaItemBytes  = 100 << 20
)

// ErrUnknownMedia means the message has no picture or video to serve.
var ErrUnknownMedia = errors.New("unknown media")

// MediaInfo describes a picture or video the UI can load from /api/media/{id}.
type MediaInfo struct {
	Kind     string `json:"kind"` // "image", "video", "audio", "sticker" or "file"
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Duration int    `json:"duration,omitempty"` // milliseconds
	// Preview is true when /api/media/{id}/preview serves a still image
	// (videos only).
	Preview bool `json:"preview,omitempty"`
	// Name is the file name suggested when saving (pictures, videos, files).
	Name string `json:"name,omitempty"`
	// Size in bytes as announced by the sender (files only; 0 = unknown).
	Size int64 `json:"size,omitempty"`
	// Expires is when LINE deletes the file from its servers (Unix ms, 0 = unknown).
	Expires int64 `json:"expires,omitempty"`
}

// mediaRef holds what is needed to download and decrypt one media message.
// It mirrors beeper/line pkg/connector/handlers (image.go, video.go).
type mediaRef struct {
	kind       string
	msgID      string
	oid        string
	sid        string
	publicPath string
	plain      bool
	opts       line.OBSDownloadOptions
	keys       []string // E2EE key material candidates
	encrypted  bool
	mime       string
	// stickerURLs are tried in order (stickers only).
	stickerURLs []string
	// stickerMD is the sticker's STK* metadata, for forwarding it.
	stickerMD map[string]string
	// size is the size the sender announced (FILE_SIZE), 0 if unknown.
	size int64
}

type mediaStore struct {
	mu   sync.Mutex
	refs map[string]*mediaRef
	// refOrder lists the refs' IDs, oldest first, for evicting them.
	refOrder []string
	cache    map[string]cachedMedia
	order    []string
	bytes    int
	// large holds the last item too big for the cache (a video of 50-100
	// MB), so the range requests of a <video> don't download it again.
	largeKey string
	large    cachedMedia
	// flights are the downloads in progress, shared by concurrent requests.
	flights map[string]*mediaFlight
}

// mediaFlight is one download that concurrent requests for the same media
// wait for. It is cancelled when every request waiting for it has gone.
type mediaFlight struct {
	done    chan struct{}
	waiters int
	cancel  context.CancelFunc
	data    []byte
	mime    string
	err     error
}

type cachedMedia struct {
	data []byte
	mime string
}

func newMediaStore() *mediaStore {
	return &mediaStore{refs: make(map[string]*mediaRef), cache: make(map[string]cachedMedia),
		flights: make(map[string]*mediaFlight)}
}

// put registers ref and reports whether there are more than maxMediaRefs
// refs, so some should be evicted.
func (s *mediaStore) put(ref *mediaRef) (full bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.refs[ref.msgID]; !ok {
		s.refOrder = append(s.refOrder, ref.msgID)
	}
	s.refs[ref.msgID] = ref
	return len(s.refs) > maxMediaRefs
}

// evict drops the oldest refs, except those in keep, until 90% of
// maxMediaRefs are left (or only refs in keep are).
func (s *mediaStore) evict(keep map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	order := s.refOrder[:0]
	for _, id := range s.refOrder {
		if len(s.refs) > maxMediaRefs*9/10 && !keep[id] {
			delete(s.refs, id)
			continue
		}
		order = append(order, id)
	}
	clear(s.refOrder[len(order):])
	s.refOrder = order
}

// registerMedia registers ref. Over maxMediaRefs it evicts the oldest refs,
// but not those of messages still held in a chat (Messages serves loaded
// chats from memory and doesn't register their media again).
func (a *App) registerMedia(ref *mediaRef) {
	if !a.media.put(ref) {
		return
	}
	keep := map[string]bool{ref.msgID: true}
	a.mu.Lock()
	for _, c := range a.chats {
		for _, list := range [][]Message{c.messages, c.pending} {
			for _, m := range list {
				if m.Media != nil {
					keep[m.ID] = true
				}
			}
		}
	}
	a.mu.Unlock()
	a.media.evict(keep)
}

func (s *mediaStore) ref(id string) *mediaRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refs[id]
}

func (s *mediaStore) cached(key string) (cachedMedia, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cache[key]
	if !ok && key == s.largeKey {
		return s.large, true
	}
	return c, ok
}

func (s *mediaStore) store(key string, c cachedMedia) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(c.data) > maxMediaCacheBytes/4 {
		s.largeKey, s.large = key, c
		return
	}
	if _, ok := s.cache[key]; ok {
		return
	}
	for s.bytes+len(c.data) > maxMediaCacheBytes && len(s.order) > 0 {
		old := s.order[0]
		s.order = s.order[1:]
		s.bytes -= len(s.cache[old].data)
		delete(s.cache, old)
	}
	s.cache[key] = c
	s.order = append(s.order, key)
	s.bytes += len(c.data)
}

// forget drops a message's media, e.g. after it was unsent.
func (s *mediaStore) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refs, id)
	s.refOrder = slices.DeleteFunc(s.refOrder, func(k string) bool { return k == id })
	for _, key := range []string{id, id + "/preview"} {
		if key == s.largeKey {
			s.largeKey, s.large = "", cachedMedia{}
		}
		if c, ok := s.cache[key]; ok {
			s.bytes -= len(c.data)
			delete(s.cache, key)
			s.order = slices.DeleteFunc(s.order, func(k string) bool { return k == key })
		}
	}
}

func (s *mediaStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.refs)
	s.refOrder = nil
	clear(s.cache)
	s.order, s.bytes = nil, 0
	s.largeKey, s.large = "", cachedMedia{}
}

// once runs fetch for key, or waits for the run already in progress. fetch
// gets a context that is cancelled only when every caller waiting for it
// has given up (a <video> aborts range requests while seeking).
func (s *mediaStore) once(ctx context.Context, key string, fetch func(context.Context) ([]byte, string, error)) ([]byte, string, error) {
	s.mu.Lock()
	f := s.flights[key]
	if f == nil {
		fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &mediaFlight{done: make(chan struct{}), cancel: cancel}
		s.flights[key] = f
		go func() {
			defer cancel()
			data, mime, err := fetch(fctx)
			s.mu.Lock()
			f.data, f.mime, f.err = data, mime, err
			if s.flights[key] == f {
				delete(s.flights, key)
			}
			s.mu.Unlock()
			close(f.done)
		}()
	}
	f.waiters++
	s.mu.Unlock()
	select {
	case <-f.done:
		return f.data, f.mime, f.err
	case <-ctx.Done():
		s.mu.Lock()
		if f.waiters--; f.waiters == 0 {
			f.cancel()
			if s.flights[key] == f {
				delete(s.flights, key)
			}
		}
		s.mu.Unlock()
		return nil, "", ctx.Err()
	}
}

// mediaInfoFor registers a picture or video message for download and returns
// what the UI needs to show it, or nil for other content.
func (a *App) mediaInfoFor(msg *line.Message, body string) *MediaInfo {
	md := msg.ContentMetadata
	var ref *mediaRef
	info := &MediaInfo{}
	switch msg.ContentType {
	case contentImage:
		ref = &mediaRef{kind: "image", msgID: msg.ID, sid: "emi"}
		switch {
		case md["DOWNLOAD_URL"] != "":
			ref.publicPath, ref.sid = md["DOWNLOAD_URL"], ""
		case md["OID"] != "":
			ref.oid = md["OID"]
		default:
			ref.oid, ref.plain, ref.sid = msg.ID, true, "m"
		}
		ref.mime = imageMimeFromMetadata(md)
		info.Kind = "image"
		info.Width, info.Height = mediaDimensions(md["MEDIA_CONTENT_INFO"])
		info.Name = "LINE-" + msg.ID + mimeExtension(ref.mime)
	case contentVideo:
		ref = &mediaRef{kind: "video", msgID: msg.ID, sid: "emv", oid: md["OID"], mime: "video/mp4"}
		if ref.oid == "" && strings.Contains(body, "OID") {
			var p struct {
				OID string `json:"OID"`
			}
			if json.Unmarshal([]byte(body), &p) == nil {
				ref.oid = p.OID
			}
		}
		if ref.oid == "" {
			ref.oid, ref.plain, ref.sid = msg.ID, true, "m"
		}
		if strings.HasSuffix(strings.ToLower(videoFileName(md, body)), ".webm") {
			ref.mime = "video/webm"
		}
		info.Kind, info.Preview = "video", true
		info.Width, info.Height = mediaDimensions(md["MEDIA_CONTENT_INFO"])
		info.Duration, _ = strconv.Atoi(md["DURATION"])
		info.Name = videoFileName(md, body)
		if info.Name == "" || strings.ContainsAny(info.Name, `/\`) {
			info.Name = "LINE-" + msg.ID + mimeExtension(ref.mime)
		}
	case contentAudio:
		// Voice messages, as the connector's handlers/audio.go: E2EE ones
		// have an OID (SID "ema"); plain ones live at r/talk/m/{messageID}.
		ref = &mediaRef{kind: "audio", msgID: msg.ID, sid: "ema", oid: md["OID"], mime: "audio/mp4"}
		if ref.oid == "" && strings.Contains(body, "OID") {
			var p struct {
				OID string `json:"OID"`
			}
			if json.Unmarshal([]byte(body), &p) == nil {
				ref.oid = p.OID
			}
		}
		if ref.oid == "" {
			ref.oid, ref.plain, ref.sid = msg.ID, true, "m"
		}
		info.Kind = "audio"
		info.Duration, _ = strconv.Atoi(md["DURATION"])
		info.Name = "LINE-voice-" + msg.ID + ".m4a"
	case contentFile:
		// Mirrors the connector's handlers/file.go: E2EE files have an OID
		// (SID "emf"); plain ones live at r/talk/m/{messageID}.
		ref = &mediaRef{kind: "file", msgID: msg.ID, sid: "emf", oid: md["OID"]}
		if ref.oid == "" {
			ref.oid, ref.plain, ref.sid = msg.ID, true, "m"
		}
		info.Kind = "file"
		info.Name = sanitizeDownloadName(videoFileName(md, body))
		if info.Name == "" {
			info.Name = "LINE-" + msg.ID + ".bin"
		}
		ref.mime = fileMime(info.Name)
		info.Size, _ = strconv.ParseInt(md["FILE_SIZE"], 10, 64)
		if info.Size < 0 {
			info.Size = 0
		}
		info.Expires = fileExpiry(md)
	case contentSticker:
		urls := stickerURLs(md)
		if urls == nil {
			return nil
		}
		stk := map[string]string{}
		for _, k := range []string{"STKPKGID", "STKID", "STKVER", "STKOPT", "STKHASH", "STKTXT"} {
			if v := md[k]; v != "" {
				stk[k] = v
			}
		}
		a.registerMedia(&mediaRef{kind: "sticker", msgID: msg.ID, stickerURLs: urls, stickerMD: stk})
		return &MediaInfo{Kind: "sticker"}
	default:
		return nil
	}
	if ref.publicPath == "" && ref.oid == "" {
		return nil
	}
	ref.opts = line.OBSDownloadOptions{OBSPop: md["OBS_POP"]}
	ref.size, _ = strconv.ParseInt(md["FILE_SIZE"], 10, 64)
	if ref.plain && mediaCategory(md) == "original" {
		ref.opts.TID = "original"
	}
	keys, encrypted, err := mediaKeys(body, md)
	if err != nil {
		return nil
	}
	ref.keys, ref.encrypted = keys, encrypted
	a.registerMedia(ref)
	return info
}

// Media downloads (or returns from the cache) a picture or video, or the
// still preview of a video.
func (a *App) Media(ctx context.Context, msgID string, preview bool) ([]byte, string, error) {
	if strings.Contains(msgID, "/") { // keys of other cached pictures
		return nil, "", ErrUnknownMedia
	}
	key := msgID
	if preview {
		key += "/preview"
	}
	if c, ok := a.media.cached(key); ok {
		return c.data, c.mime, nil
	}
	ref := a.media.ref(msgID)
	if ref == nil || (preview && ref.kind != "video") {
		return nil, "", ErrUnknownMedia
	}
	return a.media.once(ctx, key, func(ctx context.Context) ([]byte, string, error) {
		if c, ok := a.media.cached(key); ok { // finished just now
			return c.data, c.mime, nil
		}
		return a.downloadMedia(ctx, ref, key, preview)
	})
}

// errMediaTooLarge stops reading a download over maxMediaItemBytes.
var errMediaTooLarge = errors.New("media is too large")

// limitedBody fails a response body that is longer than n bytes.
type limitedBody struct {
	io.ReadCloser
	n int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.n <= 0 {
		// Anything left is over the limit.
		var one [1]byte
		k, err := b.ReadCloser.Read(one[:])
		if k > 0 {
			return 0, errMediaTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.n {
		p = p[:b.n]
	}
	k, err := b.ReadCloser.Read(p)
	b.n -= int64(k)
	return k, err
}

// limitTransport limits the response bodies of OBS downloads: the library
// reads them whole into memory.
type limitTransport struct {
	base http.RoundTripper
	max  int64
}

func (t limitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil && resp.Body != nil {
		if resp.ContentLength > t.max {
			resp.Body.Close()
			return nil, errMediaTooLarge
		}
		resp.Body = &limitedBody{resp.Body, t.max}
	}
	return resp, err
}

// limitDownloads makes c's OBS downloads fail once they exceed max bytes.
func limitDownloads(c *line.Client, max int64) *line.Client {
	hc := http.Client{}
	if c.OBSClient != nil {
		hc = *c.OBSClient
	}
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = limitTransport{base, max}
	c.OBSClient = &hc
	return c
}

func (a *App) downloadMedia(ctx context.Context, ref *mediaRef, key string, preview bool) ([]byte, string, error) {
	// The encrypted data has a 32-byte MAC after the media.
	const maxDownload = maxMediaItemBytes + sha256.Size
	if !preview && ref.size > maxDownload {
		return nil, "", fmt.Errorf("%s is too large (%d MB)", ref.kind, ref.size>>20)
	}
	if ref.kind == "sticker" {
		var errs []error
		for _, u := range ref.stickerURLs {
			data, mime, err := a.fetchImage(ctx, u)
			if err == nil {
				a.media.store(key, cachedMedia{data: data, mime: mime})
				return data, mime, nil
			}
			errs = append(errs, err)
		}
		return nil, "", fmt.Errorf("download sticker: %w", errors.Join(errs...))
	}

	oid, opts, mime := ref.oid, ref.opts, ref.mime
	if preview {
		mime = "image/jpeg"
		if ref.plain {
			opts.TID = "preview"
		} else {
			oid += "__ud-preview"
		}
	}
	talkMeta := ref.msgID
	if ref.plain {
		talkMeta = ""
	}
	data, err := callResult(a, ctx, func(c *line.Client) ([]byte, error) {
		limitDownloads(c, maxDownload)
		if ref.publicPath != "" {
			return c.DownloadOBSPublicResource(ctx, ref.publicPath)
		}
		return c.DownloadOBSWithSIDOptions(ctx, oid, talkMeta, ref.sid, opts)
	})
	if errors.Is(err, errMediaTooLarge) || len(data) > maxDownload {
		return nil, "", fmt.Errorf("%s is too large (over %d MB)", ref.kind, maxMediaItemBytes>>20)
	}
	if err != nil {
		return nil, "", fmt.Errorf("download %s: %w", ref.kind, err)
	}
	cache := true
	if ref.encrypted {
		var errs []error
		var plain []byte
		for _, k := range ref.keys {
			if plain, err = decryptMedia(data, k); err == nil {
				break
			}
			errs = append(errs, err)
		}
		if plain == nil && len(errs) > 0 && !slices.ContainsFunc(errs, func(e error) bool { return !errors.Is(e, errMediaMAC) }) {
			// No key matches the HMAC. In case LINE MACs some media in a
			// way not known here, serve what the first key decrypts as
			// before, but don't cache it, so a retry downloads it again.
			a.log.Warn().Str("kind", ref.kind).Msg("Encrypted media failed the HMAC check with every key; serving it unverified")
			plain, err = decryptMediaMAC(data, ref.keys[0], false)
			cache = false
		}
		if plain == nil {
			return nil, "", fmt.Errorf("decrypt %s: %w", ref.kind, errors.Join(errs...))
		}
		data = plain
	}
	if sniffed := http.DetectContentType(data); ref.kind != "file" && ref.kind != "audio" && (strings.HasPrefix(sniffed, "image/") ||
		(strings.HasPrefix(sniffed, "video/") && !preview)) {
		mime = sniffed
	}
	if cache {
		a.media.store(key, cachedMedia{data: data, mime: mime})
	}
	return data, mime, nil
}

// mediaKeys returns the E2EE key material candidates of a media message
// (decrypted body "keyMaterial", then metadata ENC_KM), as the connector does.
func mediaKeys(body string, md map[string]string) (keys []string, encrypted bool, err error) {
	var bodyKey string
	declared := false
	if strings.Contains(body, "keyMaterial") {
		var p map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			return nil, false, err
		}
		if raw, ok := p["keyMaterial"]; ok {
			declared = true
			if err := json.Unmarshal(raw, &bodyKey); err != nil {
				return nil, false, err
			}
		}
	}
	if bodyKey != "" {
		keys = append(keys, bodyKey)
	}
	encKM, mdDeclared := md["ENC_KM"]
	if encKM != "" && encKM != bodyKey {
		keys = append(keys, encKM)
	}
	if len(keys) == 0 {
		if declared || mdDeclared {
			return nil, true, errors.New("encrypted media has no usable key")
		}
		return nil, false, nil
	}
	return keys, true, nil
}

// errMediaMAC means the HMAC of encrypted media doesn't match: the key is
// wrong or the data is damaged.
var errMediaMAC = errors.New("encrypted media: HMAC mismatch (wrong key or damaged data)")

// decryptMedia decrypts LINE E2EE media: HKDF-SHA256(keyMaterial,
// info "FileEncryption") gives encKey(32) | macKey(32) | nonce(12); the data
// is AES-256-CTR followed by a 32-byte HMAC-SHA256 (macKey), which is checked
// first. Pictures, files and voice messages MAC the ciphertext; videos MAC
// the SHA-256 hashes of its 128 KB chunks (the connector's encryptVideoData),
// so either is accepted.
func decryptMedia(data []byte, keyMaterialB64 string) ([]byte, error) {
	return decryptMediaMAC(data, keyMaterialB64, true)
}

func decryptMediaMAC(data []byte, keyMaterialB64 string, verify bool) ([]byte, error) {
	km, err := base64.StdEncoding.DecodeString(keyMaterialB64)
	if err != nil {
		return nil, fmt.Errorf("key material: %w", err)
	}
	derived := make([]byte, 76)
	if _, err := io.ReadFull(hkdf.New(sha256.New, km, nil, []byte("FileEncryption")), derived); err != nil {
		return nil, err
	}
	if len(data) < 32 {
		return nil, errors.New("encrypted media too short")
	}
	body, tag := data[:len(data)-32], data[len(data)-32:]
	if verify && !mediaMACValid(body, tag, derived[32:64]) {
		return nil, errMediaMAC
	}
	block, err := aes.NewCipher(derived[:32])
	if err != nil {
		return nil, err
	}
	counter := make([]byte, 16)
	copy(counter, derived[64:76])
	out := make([]byte, len(body))
	cipher.NewCTR(block, counter).XORKeyStream(out, body)
	return out, nil
}

// mediaChunkSize is the chunk size of the video MAC (generateChunkHashes in
// the connector).
const mediaChunkSize = 128 << 10

func mediaMACValid(body, tag, macKey []byte) bool {
	mac := hmac.New(sha256.New, macKey)
	mac.Write(body)
	if hmac.Equal(mac.Sum(nil), tag) {
		return true
	}
	mac.Reset()
	for i := 0; i < len(body); i += mediaChunkSize {
		h := sha256.Sum256(body[i:min(i+mediaChunkSize, len(body))])
		mac.Write(h[:])
	}
	return hmac.Equal(mac.Sum(nil), tag)
}

func mediaCategory(md map[string]string) string {
	var info struct {
		Category string `json:"category"`
	}
	_ = json.Unmarshal([]byte(md["MEDIA_CONTENT_INFO"]), &info)
	return info.Category
}

func mediaDimensions(raw string) (w, h int) {
	var info struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	if json.Unmarshal([]byte(raw), &info) == nil && info.Width > 0 && info.Height > 0 {
		return info.Width, info.Height
	}
	return 0, 0
}

func imageMimeFromMetadata(md map[string]string) string {
	var info struct {
		Extension string `json:"extension"`
	}
	_ = json.Unmarshal([]byte(md["MEDIA_CONTENT_INFO"]), &info)
	switch strings.ToLower(info.Extension) {
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	}
	return "image/jpeg"
}

func videoFileName(md map[string]string, body string) string {
	if n := md["FILE_NAME"]; n != "" {
		return n
	}
	var p struct {
		FileName string `json:"fileName"`
	}
	if strings.Contains(body, "fileName") && json.Unmarshal([]byte(body), &p) == nil {
		return p.FileName
	}
	return ""
}

// fileMime guesses a file's type from its name, for serving it.
func fileMime(name string) string {
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); t != "" {
		return t
	}
	return "application/octet-stream"
}

// sanitizeDownloadName keeps only the last path element of a sender-chosen name.
func sanitizeDownloadName(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if name == "." || name == ".." {
		return ""
	}
	return name
}

// fileExpiry reads when LINE deletes a file (FILE_EXPIRE_TIMESTAMP, ms or s).
func fileExpiry(md map[string]string) int64 {
	v, err := strconv.ParseInt(md["FILE_EXPIRE_TIMESTAMP"], 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	if v < 1e12 { // seconds
		v *= 1000
	}
	return v
}

func mimeExtension(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "video/webm":
		return ".webm"
	case "video/mp4":
		return ".mp4"
	}
	return ".jpg"
}

// stickerURLs returns the LINE sticker image URLs for a sticker message, the
// preferred one (animated / popup when available) first, as beeper/line does.
func stickerURLs(md map[string]string) []string {
	id := md["STKID"]
	if id == "" || len(id) > 20 || strings.Trim(id, "0123456789") != "" {
		return nil
	}
	base := "https://stickershop.line-scdn.net/stickershop/v1/sticker/" + id + "/android"
	if hash := md["STKHASH"]; hash != "" {
		base = "https://stickershop.line-scdn.net/stickershop/v2/sticker/" + id + "/" + url.PathEscape(hash) + "/android"
	}
	static := base + "/sticker.png"
	switch md["STKOPT"] {
	case "A", "AS":
		return []string{base + "/sticker_animation.png", static}
	case "P", "PS":
		return []string{base + "/sticker_popup.png", static}
	}
	return []string{static}
}
