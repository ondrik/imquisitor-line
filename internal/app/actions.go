package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/beeper/line/pkg/line"
)

// UnsendPeriod is how long after sending LINE lets the sender unsend a message.
const UnsendPeriod = 24 * time.Hour

// errUnsendTooOld replaces LINE's "message too old" TalkException (code 71).
var errUnsendTooOld = errors.New("LINE only lets you unsend a message within 24 hours of sending it")

// Unsend takes back one of the user's messages (LINE allows it for 24 hours).
func (a *App) Unsend(ctx context.Context, chatID, msgID string) error {
	if !validMessageID(msgID) {
		return errors.New("invalid message")
	}
	a.mu.Lock()
	chat := a.chats[chatID]
	var msg *Message
	if chat != nil {
		if i := slices.IndexFunc(chat.messages, func(m Message) bool { return m.ID == msgID }); i >= 0 {
			msg = &chat.messages[i]
		}
	}
	mine := msg != nil && msg.FromMe
	tooOld := mine && msg.Time > 0 && time.Since(time.UnixMilli(msg.Time)) >= UnsendPeriod
	a.mu.Unlock()
	if chat == nil {
		return errUnknownChat
	}
	if !mine {
		return errors.New("only your own messages can be unsent")
	}
	if tooOld {
		return errUnsendTooOld
	}
	seq := a.nextReqSeq(false)
	if err := a.call(ctx, func(c *line.Client) error { return c.UnsendMessage(seq, msgID) }); err != nil {
		// LINE's clock decides; this also covers a message that crossed
		// the limit just now, or whose time we don't know.
		if strings.Contains(err.Error(), "message too old") {
			return errUnsendTooOld
		}
		return fmt.Errorf("unsend failed: %w", err)
	}
	a.removeMessage(chatID, msgID, false)
	return nil
}

// Person is a LINE user the user can start a chat with.
type Person struct {
	MID       string `json:"mid"`
	Name      string `json:"name"`
	HasAvatar bool   `json:"has_avatar,omitempty"`
}

// Friends lists the user's LINE friends, by name.
func (a *App) Friends(ctx context.Context) ([]Person, error) {
	ids, err := callResult(a, ctx, func(c *line.Client) ([]string, error) { return c.GetAllContactIds() })
	if err != nil {
		return nil, err
	}
	a.ensureContacts(ctx, ids)
	out := make([]Person, 0, len(ids))
	for _, id := range ids {
		if !isUserMID(id) {
			continue
		}
		name, pic := a.contactInfo(id)
		out = append(out, Person{MID: id, Name: name, HasAvatar: pic})
	}
	slices.SortFunc(out, func(x, y Person) int { return strings.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name)) })
	return out, nil
}

// FindUser looks a user up by their LINE ID (the one people can search for).
func (a *App) FindUser(ctx context.Context, userID string) (*Person, error) {
	userID = strings.TrimPrefix(strings.TrimSpace(userID), "@")
	if userID == "" || len(userID) > 64 {
		return nil, errors.New("enter a LINE ID")
	}
	c, err := callResult(a, ctx, func(cl *line.Client) (*line.Contact, error) { return cl.FindContactByUserid(userID) })
	if err != nil || c == nil || !isUserMID(c.Mid) {
		return nil, fmt.Errorf("no LINE user with the ID %q (they may not allow being found by ID)", userID)
	}
	name := c.EffectiveDisplayName()
	if name == "" {
		name = "LINE user"
	}
	a.mu.Lock()
	if _, ok := a.contacts[c.Mid]; !ok {
		a.contacts[c.Mid] = contact{name: name, picture: c.PicturePath}
	}
	a.mu.Unlock()
	return &Person{MID: c.Mid, Name: name, HasAvatar: c.PicturePath != ""}, nil
}

// OpenChat adds a 1:1 chat with a user to the chat list (if it isn't there).
func (a *App) OpenChat(ctx context.Context, mid string) (*Chat, error) {
	if !isUserMID(mid) || mid == a.selfMid() {
		return nil, errors.New("invalid user")
	}
	a.ensureContacts(ctx, []string{mid})
	name, pic := a.contactInfo(mid)
	a.mu.Lock()
	chat := a.chats[mid]
	if chat == nil {
		chat = &chatEntry{Chat: Chat{ID: mid, Name: name, LastTime: time.Now().UnixMilli()}}
		a.chats[mid] = chat
	}
	out := chat.Chat
	out.HasAvatar = pic
	a.mu.Unlock()
	a.publishChats()
	return &out, nil
}

// Forward sends a copy of a message to another chat: text as text, stickers
// as stickers, and pictures, videos, voice messages and files as files.
func (a *App) Forward(ctx context.Context, fromChat, msgID, toChat string) (*Message, error) {
	a.mu.Lock()
	var src *Message
	if chat := a.chats[fromChat]; chat != nil {
		if i := slices.IndexFunc(chat.messages, func(m Message) bool { return m.ID == msgID }); i >= 0 {
			m := chat.messages[i]
			src = &m
		}
	}
	a.mu.Unlock()
	if src == nil {
		return nil, errors.New("message not found")
	}
	switch {
	case src.Media != nil && src.Media.Kind == "sticker":
		ref := a.media.ref(msgID)
		if ref == nil || ref.stickerMD["STKID"] == "" {
			return nil, errors.New("this sticker can't be forwarded")
		}
		return a.sendStickerMetadata(ctx, toChat, ref.stickerMD, "")
	case src.Media != nil:
		data, _, err := a.Media(ctx, msgID, false)
		if err != nil {
			return nil, err
		}
		name := src.Media.Name
		if name == "" {
			name = "LINE-" + msgID
		}
		return a.SendFile(ctx, toChat, name, data)
	case src.Location != nil:
		l := src.Location
		text := strings.TrimSpace(l.Title + "\n" + l.Address)
		text = strings.TrimSpace(text + "\n" + mapsURL(l))
		return a.Send(ctx, toChat, text, "", nil, nil)
	case src.Call != nil || src.Post != nil || src.Contact != nil || src.Placeholder:
		return nil, errors.New("this kind of message can't be forwarded")
	}
	return a.Send(ctx, toChat, src.Text, "", nil, nil)
}

func mapsURL(l *LocationInfo) string {
	return fmt.Sprintf("https://maps.apple.com/?ll=%f,%f&q=%s", l.Lat, l.Lon, url.QueryEscape(l.Title))
}

// LinkPreview describes a web page linked in a message.
type LinkPreview struct {
	URL    string `json:"url"`
	Domain string `json:"domain,omitempty"`
	Title  string `json:"title,omitempty"`
	Text   string `json:"text,omitempty"`
	// Image is set when /api/link-image?u=… serves the page's picture.
	Image string `json:"image,omitempty"`
}

type linkPreviews struct {
	mu    sync.Mutex
	cache map[string]*LinkPreview // nil value: no preview
}

const maxLinkPreviews = 500

// Preview returns a preview of a web page, from LINE's page info service
// (which the LINE apps use too).
func (a *App) Preview(ctx context.Context, rawURL string) (*LinkPreview, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(rawURL) > 2000 {
		return nil, errors.New("invalid link")
	}
	p := &a.previews
	p.mu.Lock()
	if v, ok := p.cache[rawURL]; ok {
		p.mu.Unlock()
		return v, nil
	}
	p.mu.Unlock()
	info, err := callResult(a, ctx, func(c *line.Client) (*line.PageInfoResult, error) { return c.GetPageInfo(rawURL) })
	var out *LinkPreview
	if err == nil && info != nil && (info.Title != "" || info.Summary != "") {
		out = &LinkPreview{URL: rawURL, Domain: info.Domain, Title: clip(info.Title, 200), Text: clip(info.Summary, 300)}
		if out.Domain == "" {
			out.Domain = u.Hostname()
		}
		for _, img := range []string{info.Obs.CDN, info.Image} {
			if lineImageURL(img) {
				out.Image = img
				break
			}
		}
	} else if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		// A failure (LINE unavailable, not logged in…) may be temporary:
		// only a real "no preview" answer is cached.
		return nil, nil
	}
	p.mu.Lock()
	if p.cache == nil || len(p.cache) >= maxLinkPreviews {
		p.cache = make(map[string]*LinkPreview)
	}
	p.cache[rawURL] = out
	p.mu.Unlock()
	return out, nil
}

// lineImageURL accepts only HTTPS pictures on LINE's servers, so a message
// can't make the helper fetch arbitrary (e.g. local network) addresses.
func lineImageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return strings.HasSuffix(h, ".line-scdn.net") || strings.HasSuffix(h, ".line-apps.com") || strings.HasSuffix(h, ".line.me")
}

// errRedirectOffLINE refuses a redirect to an address lineImageURL rejects.
var errRedirectOffLINE = errors.New("redirect off LINE's servers refused")

// lineOnly returns a copy of c that follows redirects only to addresses
// lineImageURL accepts: checking the first URL alone would let an open
// redirect on a LINE host send the helper to a local network address.
func lineOnly(c *http.Client) *http.Client {
	cc := *c
	cc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if !lineImageURL(req.URL.String()) {
			return errRedirectOffLINE
		}
		if c.CheckRedirect != nil {
			return c.CheckRedirect(req, via)
		}
		return nil
	}
	return &cc
}

// LinkImage returns a link preview's picture.
func (a *App) LinkImage(ctx context.Context, raw string) ([]byte, string, error) {
	if !lineImageURL(raw) {
		return nil, "", ErrUnknownMedia
	}
	key := "link/" + raw
	if c, ok := a.media.cached(key); ok {
		return c.data, c.mime, nil
	}
	data, mime, err := a.fetchImage(ctx, raw)
	if err != nil {
		return nil, "", err
	}
	a.media.store(key, cachedMedia{data: data, mime: mime})
	return data, mime, nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
