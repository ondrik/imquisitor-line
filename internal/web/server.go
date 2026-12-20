// Package web serves the browser UI and its JSON API on 127.0.0.1.
//
// Security model: the server only listens on loopback, rejects requests whose
// Host header isn't 127.0.0.1:<port> or localhost:<port> (DNS rebinding),
// requires a cookie that is only handed out for the secret printed at startup,
// and requires a matching Origin on every state-changing request (other
// servers on 127.0.0.1 count as same-site, so SameSite alone isn't enough).
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/ondrik/imquisitor-line/internal/app"
)

//go:embed ui/index.html ui/favicon.svg
var uiFiles embed.FS

// Backend is the LINE side the server talks to (implemented by *app.App).
type Backend interface {
	Status() app.Status
	Chats() []app.Chat
	Messages(ctx context.Context, chatID string) ([]app.Message, error)
	OlderMessages(ctx context.Context, chatID string) ([]app.Message, bool, error)
	Send(ctx context.Context, chatID, text, replyTo string, mentions []app.Mention, emoji []app.InlineEmoji) (*app.Message, error)
	Members(ctx context.Context, chatID string) ([]app.Member, error)
	SendFile(ctx context.Context, chatID, name string, data []byte) (*app.Message, error)
	MarkRead(ctx context.Context, chatID string) error
	React(ctx context.Context, chatID, msgID string, choice app.ReactionChoice) error
	Sticon(ctx context.Context, product, emoji string) ([]byte, string, error)
	StickerPacks(ctx context.Context) ([]app.StickerPack, error)
	SuggestStickers(ctx context.Context, q string) app.StickerSuggestions
	EmojiPacks(ctx context.Context) ([]app.EmojiPack, error)
	StickerImage(ctx context.Context, packID, stickerID string) ([]byte, string, error)
	SendSticker(ctx context.Context, chatID, packID, stickerID, replyTo string) (*app.Message, error)
	SetMuted(chatID string, muted bool) error
	AcceptInvite(ctx context.Context, chatID string) error
	DeclineInvite(ctx context.Context, chatID string) error
	Reads(chatID string) map[string]int64
	Unsend(ctx context.Context, chatID, msgID string) error
	Friends(ctx context.Context) ([]app.Person, error)
	FindUser(ctx context.Context, userID string) (*app.Person, error)
	OpenChat(ctx context.Context, mid string) (*app.Chat, error)
	Forward(ctx context.Context, fromChat, msgID, toChat string) (*app.Message, error)
	Preview(ctx context.Context, rawURL string) (*app.LinkPreview, error)
	LinkImage(ctx context.Context, rawURL string) ([]byte, string, error)
	Avatar(ctx context.Context, chatID string) ([]byte, string, error)
	UserAvatar(ctx context.Context, mid string) ([]byte, string, error)
	Media(ctx context.Context, msgID string, preview bool) ([]byte, string, error)
	StartQRLogin() error
	StartEmailLogin(email, password string) error
	CancelLogin()
	QRCodePNG() []byte
	Logout(ctx context.Context) error
	Subscribe() (<-chan app.Event, func())
}

// Server is the HTTP handler.
type Server struct {
	backend Backend
	secret  string
	port    int
	log     zerolog.Logger
	index   string
	favicon []byte
	mux     *http.ServeMux
	done    chan struct{}
}

// New creates a server for the given listening port.
func New(backend Backend, secret string, port int, log zerolog.Logger) *Server {
	index, _ := uiFiles.ReadFile("ui/index.html")
	favicon, _ := uiFiles.ReadFile("ui/favicon.svg")
	s := &Server{
		backend: backend,
		secret:  secret,
		port:    port,
		log:     log,
		index:   string(index),
		favicon: favicon,
		mux:     http.NewServeMux(),
		done:    make(chan struct{}),
	}
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("GET /api/chats", s.handleChats)
	s.mux.HandleFunc("GET /api/chats/{id}/messages", s.handleMessages)
	s.mux.HandleFunc("GET /api/chats/{id}/members", s.handleMembers)
	s.mux.HandleFunc("GET /api/chats/{id}/older", s.handleOlder)
	s.mux.HandleFunc("POST /api/chats/{id}/send", s.handleSend)
	s.mux.HandleFunc("POST /api/chats/{id}/files", s.handleSendFile)
	s.mux.HandleFunc("POST /api/chats/{id}/read", s.handleRead)
	s.mux.HandleFunc("POST /api/chats/{id}/react", s.handleReact)
	s.mux.HandleFunc("POST /api/chats/{id}/sticker", s.handleSendSticker)
	s.mux.HandleFunc("GET /api/reactions", s.handleReactionOptions)
	s.mux.HandleFunc("GET /api/stickers", s.handleStickerPacks)
	s.mux.HandleFunc("GET /api/stickers/suggest", s.handleSuggestStickers)
	s.mux.HandleFunc("GET /api/emoji", s.handleEmojiPacks)
	s.mux.HandleFunc("GET /api/sticon/{product}/{emoji}", s.handleSticon)
	s.mux.HandleFunc("GET /api/sticker/{pack}/{sticker}", s.handleStickerImage)
	s.mux.HandleFunc("POST /api/chats/{id}/mute", s.handleMute)
	s.mux.HandleFunc("POST /api/chats/{id}/accept", s.handleAccept)
	s.mux.HandleFunc("POST /api/chats/{id}/decline", s.handleDecline)
	s.mux.HandleFunc("GET /api/chats/{id}/reads", s.handleReads)
	s.mux.HandleFunc("POST /api/chats/{id}/unsend", s.handleUnsend)
	s.mux.HandleFunc("POST /api/chats/{id}/forward", s.handleForward)
	s.mux.HandleFunc("GET /api/friends", s.handleFriends)
	s.mux.HandleFunc("POST /api/find-user", s.handleFindUser)
	s.mux.HandleFunc("POST /api/open-chat", s.handleOpenChat)
	s.mux.HandleFunc("GET /api/preview", s.handlePreview)
	s.mux.HandleFunc("GET /api/link-image", s.handleLinkImage)
	s.mux.HandleFunc("GET /api/avatar/{id}", s.handleAvatar)
	s.mux.HandleFunc("GET /api/user-avatar/{id}", s.handleUserAvatar)
	s.mux.HandleFunc("GET /api/media/{id}", s.handleMedia)
	s.mux.HandleFunc("GET /api/media/{id}/{part}", s.handleMedia)
	s.mux.HandleFunc("POST /api/login/qr", s.handleLoginQR)
	s.mux.HandleFunc("POST /api/login/email", s.handleLoginEmail)
	s.mux.HandleFunc("POST /api/login/cancel", s.handleLoginCancel)
	s.mux.HandleFunc("GET /api/login/qr.png", s.handleQRCode)
	s.mux.HandleFunc("POST /api/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	return s
}

// Close ends open event streams so the HTTP server can shut down.
func (s *Server) Close() { close(s.done) }

func (s *Server) cookieName() string { return "imql_" + strconv.Itoa(s.port) }

// ServeHTTP applies the security checks and dispatches.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	if !s.validHost(r.Host) {
		http.Error(w, "invalid host", http.StatusMisdirectedRequest)
		return
	}
	if r.URL.Path == "/favicon.ico" || r.URL.Path == "/favicon.svg" {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "max-age=86400")
		_, _ = w.Write(s.favicon)
		return
	}
	if r.URL.Path == "/" && r.Method == http.MethodGet && r.URL.Query().Has("key") {
		s.handleKey(w, r)
		return
	}
	if !s.authorized(r) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "Open the URL printed by imquisitor-line (run `imquisitor-line url`).\n")
		}
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.validOrigin(r.Header.Get("Origin")) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) validHost(host string) bool {
	port := strconv.Itoa(s.port)
	return host == "127.0.0.1:"+port || host == "localhost:"+port
}

func (s *Server) validOrigin(origin string) bool {
	port := strconv.Itoa(s.port)
	return origin == "http://127.0.0.1:"+port || origin == "http://localhost:"+port
}

func (s *Server) authorized(r *http.Request) bool {
	c, err := r.Cookie(s.cookieName())
	return err == nil && s.validSecret(c.Value)
}

func (s *Server) validSecret(v string) bool {
	return v != "" && subtle.ConstantTimeCompare([]byte(v), []byte(s.secret)) == 1
}

// handleKey exchanges the secret in the URL for a cookie and redirects to a
// URL without it.
func (s *Server) handleKey(w http.ResponseWriter, r *http.Request) {
	if !s.validSecret(r.URL.Query().Get("key")) {
		http.Error(w, "invalid key", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     s.cookieName(),
		Value:    s.secret,
		Path:     "/",
		MaxAge:   10 * 365 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	nonceBytes := make([]byte, 18)
	_, _ = rand.Read(nonceBytes)
	nonce := base64.StdEncoding.EncodeToString(nonceBytes)
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'nonce-"+nonce+"'; "+
			"img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, strings.ReplaceAll(s.index, "{{NONCE}}", nonce))
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.backend.Status())
}

func (s *Server) handleChats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.backend.Chats())
}

func (s *Server) chatID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	// Only chats from the chat list are accepted; LINE IDs aren't always
	// plain alphanumeric MIDs.
	if id != "" && len(id) <= 256 {
		for _, c := range s.backend.Chats() {
			if c.ID == id {
				return id, true
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "unknown chat"})
	return "", false
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" || len(id) > 256 {
		http.NotFound(w, r)
		return
	}
	data, contentType, err := s.backend.Media(r.Context(), id, r.PathValue("part") == "preview")
	if err != nil {
		if errors.Is(err, app.ErrUnknownMedia) {
			http.NotFound(w, r)
			return
		}
		if !errors.Is(err, context.Canceled) {
			s.log.Warn().Str("error", app.SanitizeError(err)).Msg("Loading media failed")
		}
		s.apiError(w, err)
		return
	}
	// Only passive media is shown inline; anything else (HTML, SVG, XML…,
	// typed by the file name the sender chose) is a download and never runs
	// on this origin.
	base, _, _ := strings.Cut(contentType, ";")
	base = strings.ToLower(strings.TrimSpace(base))
	inline := (strings.HasPrefix(base, "image/") && base != "image/svg+xml") ||
		strings.HasPrefix(base, "video/") || strings.HasPrefix(base, "audio/")
	if !inline {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if name := r.URL.Query().Get("save"); name != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	} else if !inline {
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	// ServeContent handles Range requests, which <video> needs for seeking.
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	msgs, err := s.backend.Messages(r.Context(), id)
	if err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, msgs)
}

func (s *Server) handleOlder(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	msgs, more, err := s.backend.OlderMessages(r.Context(), id)
	if err != nil {
		s.apiError(w, err)
		return
	}
	if msgs == nil {
		msgs = []app.Message{}
	}
	writeJSON(w, map[string]any{"messages": msgs, "has_more": more})
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	var body struct {
		Text     string            `json:"text"`
		ReplyTo  string            `json:"reply_to"`
		Mentions []app.Mention     `json:"mentions"`
		Emoji    []app.InlineEmoji `json:"emoji"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	msg, err := s.backend.Send(r.Context(), id, body.Text, body.ReplyTo, body.Mentions, body.Emoji)
	if err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, msg)
}

func (s *Server) handleReact(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	var body struct {
		Message string `json:"message"`
		app.ReactionChoice
	}
	if !readJSON(w, r, &body) {
		return
	}
	if err := s.backend.React(r.Context(), id, body.Message, body.ReactionChoice); err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleSendSticker(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	var body struct {
		Pack    string `json:"pack"`
		Sticker string `json:"sticker"`
		ReplyTo string `json:"reply_to"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	msg, err := s.backend.SendSticker(r.Context(), id, body.Pack, body.Sticker, body.ReplyTo)
	if err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, msg)
}

func (s *Server) handleReactionOptions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, app.ReactionOptions())
}

func (s *Server) handleStickerPacks(w http.ResponseWriter, r *http.Request) {
	packs, err := s.backend.StickerPacks(r.Context())
	if err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, packs)
}

// handleSuggestStickers serves the owned stickers matching ?q=word
// (experimental); it never fails, an empty list is the answer to any problem.
func (s *Server) handleSuggestStickers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.backend.SuggestStickers(r.Context(), r.URL.Query().Get("q")))
}

func (s *Server) handleEmojiPacks(w http.ResponseWriter, r *http.Request) {
	packs, err := s.backend.EmojiPacks(r.Context())
	if err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, packs)
}

func (s *Server) handleSticon(w http.ResponseWriter, r *http.Request) {
	data, contentType, err := s.backend.Sticon(r.Context(), r.PathValue("product"), r.PathValue("emoji"))
	s.serveImage(w, r, data, contentType, err)
}

func (s *Server) handleStickerImage(w http.ResponseWriter, r *http.Request) {
	data, contentType, err := s.backend.StickerImage(r.Context(), r.PathValue("pack"), r.PathValue("sticker"))
	s.serveImage(w, r, data, contentType, err)
}

func (s *Server) handleMute(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	var body struct {
		Muted bool `json:"muted"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	s.reply(w, nil, s.backend.SetMuted(id, body.Muted))
}

func (s *Server) handleAccept(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.chatID(w, r); ok {
		s.reply(w, nil, s.backend.AcceptInvite(r.Context(), id))
	}
}

func (s *Server) handleDecline(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.chatID(w, r); ok {
		s.reply(w, nil, s.backend.DeclineInvite(r.Context(), id))
	}
}

func (s *Server) handleReads(w http.ResponseWriter, r *http.Request) {
	if id, ok := s.chatID(w, r); ok {
		reads := s.backend.Reads(id)
		if reads == nil {
			reads = map[string]int64{}
		}
		writeJSON(w, reads)
	}
}

func (s *Server) handleUnsend(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	var body struct {
		Message string `json:"message"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	s.reply(w, nil, s.backend.Unsend(r.Context(), id, body.Message))
}

func (s *Server) handleForward(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	var body struct {
		Message string `json:"message"`
		To      string `json:"to"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	known := false
	for _, c := range s.backend.Chats() {
		known = known || c.ID == body.To
	}
	if !known {
		jsonError(w, http.StatusNotFound, "unknown chat")
		return
	}
	msg, err := s.backend.Forward(r.Context(), id, body.Message, body.To)
	s.reply(w, msg, err)
}

func (s *Server) handleFriends(w http.ResponseWriter, r *http.Request) {
	people, err := s.backend.Friends(r.Context())
	s.reply(w, people, err)
}

func (s *Server) handleFindUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	p, err := s.backend.FindUser(r.Context(), body.ID)
	s.reply(w, p, err)
}

func (s *Server) handleOpenChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MID string `json:"mid"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	c, err := s.backend.OpenChat(r.Context(), body.MID)
	s.reply(w, c, err)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	p, err := s.backend.Preview(r.Context(), r.URL.Query().Get("url"))
	if err == nil && p == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "null\n")
		return
	}
	s.reply(w, p, err)
}

func (s *Server) handleLinkImage(w http.ResponseWriter, r *http.Request) {
	data, contentType, err := s.backend.LinkImage(r.Context(), r.URL.Query().Get("u"))
	s.serveImage(w, r, data, contentType, err)
}

// reply writes v (or {"ok":true} when v is nil) or the error.
func (s *Server) reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		s.apiError(w, err)
		return
	}
	if v == nil {
		v = map[string]bool{"ok": true}
	}
	writeJSON(w, v)
}

// serveImage serves a sticker or emoji picture, which never changes.
func (s *Server) serveImage(w http.ResponseWriter, r *http.Request, data []byte, contentType string, err error) {
	if errors.Is(err, app.ErrUnknownMedia) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.apiError(w, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = w.Write(data)
}

// maxUploadBytes caps an uploaded file; the multipart request may be a little
// bigger.
const maxUploadBytes = app.MaxFileSize

// handleSendFile sends one file, the multipart/form-data part named "file".
func (s *Server) handleSendFile(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	tooLarge := func() {
		jsonError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file is larger than %d MB", maxUploadBytes>>20))
	}
	if r.ContentLength > maxUploadBytes+64<<10 {
		tooLarge()
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+64<<10)
	mr, err := r.MultipartReader()
	if err != nil {
		jsonError(w, http.StatusUnsupportedMediaType, "expected multipart/form-data")
		return
	}
	var name string
	var data []byte
	for {
		part, err := mr.NextPart()
		if err != nil {
			var maxErr *http.MaxBytesError
			switch {
			case errors.As(err, &maxErr):
				tooLarge()
			case errors.Is(err, io.EOF):
				jsonError(w, http.StatusBadRequest, "no file in the request")
			default:
				jsonError(w, http.StatusBadRequest, "invalid multipart request")
			}
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		name = part.FileName()
		data, err = io.ReadAll(io.LimitReader(part, maxUploadBytes+1))
		_ = part.Close()
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || len(data) > maxUploadBytes {
			tooLarge()
			return
		}
		if err != nil {
			jsonError(w, http.StatusBadRequest, "invalid multipart request")
			return
		}
		break
	}
	if len(data) == 0 {
		jsonError(w, http.StatusBadRequest, "empty file")
		return
	}
	msg, err := s.backend.SendFile(r.Context(), id, name, data)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.log.Warn().Str("error", app.SanitizeError(err)).Int("size", len(data)).Msg("Sending file failed")
		}
		s.apiError(w, err)
		return
	}
	writeJSON(w, msg)
}

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	if err := s.backend.MarkRead(r.Context(), id); err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, struct{}{})
}

func (s *Server) handleAvatar(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	data, contentType, err := s.backend.Avatar(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write(data)
}

func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	id, ok := s.chatID(w, r)
	if !ok {
		return
	}
	members, err := s.backend.Members(r.Context(), id)
	if err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, members)
}

func (s *Server) handleUserAvatar(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" || len(id) > 256 {
		http.NotFound(w, r)
		return
	}
	data, contentType, err := s.backend.UserAvatar(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write(data)
}

func (s *Server) handleLoginQR(w http.ResponseWriter, r *http.Request) {
	if err := s.backend.StartQRLogin(); err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, s.backend.Status())
}

func (s *Server) handleLoginEmail(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if err := s.backend.StartEmailLogin(body.Email, body.Password); err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, s.backend.Status())
}

func (s *Server) handleLoginCancel(w http.ResponseWriter, r *http.Request) {
	s.backend.CancelLogin()
	writeJSON(w, s.backend.Status())
}

func (s *Server) handleQRCode(w http.ResponseWriter, r *http.Request) {
	png := s.backend.QRCodePNG()
	if png == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(png)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.backend.Logout(r.Context()); err != nil {
		s.apiError(w, err)
		return
	}
	writeJSON(w, s.backend.Status())
}

// handleEvents streams events to the browser (server-sent events).
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	events, unsubscribe := s.backend.Subscribe()
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "retry: 3000\n\n")
	flusher.Flush()
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.done:
			return
		case <-heartbeat.C:
			_, _ = io.WriteString(w, ": ping\n\n")
		case evt := <-events:
			data, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			_, _ = io.WriteString(w, "data: "+string(data)+"\n\n")
		}
		flusher.Flush()
	}
}

func (s *Server) apiError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, context.Canceled) {
		status = http.StatusRequestTimeout
	}
	// Errors may quote LINE responses, so they go to the local UI only, not the log.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()[:min(len(err.Error()), 500)]})
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "expected JSON", http.StatusUnsupportedMediaType)
		return false
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return false
	}
	return true
}
