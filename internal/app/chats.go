package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

const (
	messageBoxPageLimit   = 100
	contactFetchBatchSize = 100
	chatFetchBatchSize    = 20
	maxAvatarBytes        = 2 << 20
	maxAvatarCache        = 300
)

type avatar struct {
	data        []byte
	contentType string
}

// loadChats (re)builds the chat list from LINE's message boxes plus the
// groups the user is a member of. Unread counts come from the message boxes.
func (a *App) loadChats(ctx context.Context, r *run, mgr *e2ee.Manager) error {
	var boxes []line.MessageBox
	opts := line.MessageBoxesOptions{
		ActiveOnly:                     true,
		MessageBoxCountLimit:           messageBoxPageLimit,
		WithUnreadCount:                true,
		LastMessagesPerMessageBoxCount: 1,
	}
	seen := make(map[string]bool)
	// Chats changed by live messages after this point are newer than the
	// snapshot; see the merge below.
	a.mu.Lock()
	startSeq := a.ingestSeq
	a.mu.Unlock()
	for {
		res, err := callResult(a, ctx, func(c *line.Client) (*line.MessageBoxesResponse, error) {
			return c.GetMessageBoxes(opts)
		})
		if err != nil {
			return fmt.Errorf("get message boxes: %w", err)
		}
		boxes = append(boxes, res.MessageBoxes...)
		if !res.HasNext || len(res.MessageBoxes) == 0 {
			break
		}
		next := res.MessageBoxes[len(res.MessageBoxes)-1].ID
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		opts.MinChatID = next
	}
	groups, err := callResult(a, ctx, func(c *line.Client) (*line.GetAllChatMidsResponse, error) {
		return c.GetAllChatMids(true, true)
	})
	if err != nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to list groups")
		groups = &line.GetAllChatMidsResponse{}
	}

	entries := make(map[string]*chatEntry)
	counts := make(map[string]int)
	add := func(id string) *chatEntry {
		if e := entries[id]; e != nil {
			return e
		}
		e := &chatEntry{Chat: Chat{ID: id, Group: isGroupMID(id)}}
		entries[id] = e
		return e
	}
	for i := range boxes {
		box := &boxes[i]
		if box.ID == "" {
			continue
		}
		e := add(box.ID)
		if n, err := box.UnreadCount.Int64(); err == nil && n > 0 {
			counts[box.ID] = int(n)
		}
		if len(box.LastMessages) > 0 {
			last := &box.LastMessages[0]
			e.LastTime, e.lastMsgID = messageTime(last), last.ID
		} else if box.LastDeliveredMessageID != nil {
			e.lastMsgID = box.LastDeliveredMessageID.MessageID
			e.LastTime, _ = box.LastDeliveredMessageID.DeliveredTime.Int64()
		}
	}
	for _, id := range groups.MemberChatMids {
		add(id)
	}
	for _, id := range groups.InvitedChatMids {
		if isGroupMID(id) && entries[id] == nil {
			add(id).Invited = true
		}
	}

	var users []string
	for id := range entries {
		if isUserMID(id) {
			users = append(users, id)
		}
	}
	a.ensureContacts(ctx, users)
	filled := a.fillChatInfo(ctx, entries)

	a.mu.Lock()
	// A run that was cancelled meanwhile (LINE ended the session, logout, a
	// new run) must not put its snapshot back.
	for _, c := range []context.Context{ctx, r.ctx} {
		if c.Err() != nil {
			a.mu.Unlock()
			return context.Cause(c)
		}
	}
	// Keep what live messages and reads changed while the snapshot was being
	// fetched: the newer last message and preview, the higher unread count
	// (or the live one if the chat was read since), and chats that the
	// snapshot doesn't have yet.
	for id, old := range a.chats {
		changed, read := old.seq > startSeq, old.readSeq > startSeq
		if !changed && !read {
			continue
		}
		e := entries[id]
		if e == nil {
			if changed {
				entries[id] = old
				counts[id] = a.unread.Get(id)
			}
			continue
		}
		if changed && old.LastTime >= e.LastTime {
			e.LastTime, e.lastMsgID = old.LastTime, old.lastMsgID
			e.Preview, e.PreviewSticker, e.PreviewEmoji = old.Preview, old.PreviewSticker, old.PreviewEmoji
		}
		e.seq, e.readSeq, e.pending = old.seq, old.readSeq, old.pending
		if read {
			// The live count is 0 or the messages that came after the read.
			counts[id] = a.unread.Get(id)
		} else {
			counts[id] = max(counts[id], a.unread.Get(id))
		}
	}
	for id, e := range entries {
		if old := a.chats[id]; old != e {
			if !filled[id] && old != nil && old.Name != "" && old.Name != "…" {
				// LINE didn't answer for this chat (a transient error): keep
				// what was known instead of "Group" with no picture, unmuted.
				e.Name, e.picture, e.MutedInLINE = old.Name, old.picture, old.MutedInLINE
			}
			setDefaultName(e)
		}
		if old := a.chats[id]; old != nil && old != e && counts[id] > 0 {
			// An unread @mention stays marked while the chat is unread.
			e.Mentioned = e.Mentioned || old.Mentioned
		}
		if old := a.chats[id]; old != nil && old.loaded {
			e.loaded, e.messages, e.checkedID = true, old.messages, old.checkedID
			e.older, e.noMore = old.older, old.noMore
		}
		if old := a.chats[id]; old != nil {
			e.ReadUntil, e.InvitedBy = old.ReadUntil, old.InvitedBy
		}
		if e.Preview == "" && a.chats[id] != nil {
			e.Preview, e.PreviewSticker, e.PreviewEmoji = a.chats[id].Preview, a.chats[id].PreviewSticker, a.chats[id].PreviewEmoji
		}
	}
	a.chats = entries
	a.unread.Reset(counts)
	a.mu.Unlock()
	a.publishChats()
	a.publishUnread()

	r.bg.Go(func() { a.loadPreviews(r.ctx, mgr, boxes) })
	return nil
}

// reloadChatsAsync reloads the chat list in the background, e.g. after LINE
// asked for a full sync.
func (a *App) reloadChatsAsync(r *run, mgr *e2ee.Manager) {
	r.bg.Go(func() {
		if err := a.loadChats(r.ctx, r, mgr); err != nil && r.ctx.Err() == nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Reloading chats failed")
		}
	})
}

// loadPreviews decrypts the last message of each chat for the chat list.
func (a *App) loadPreviews(ctx context.Context, mgr *e2ee.Manager, boxes []line.MessageBox) {
	self := a.selfMid()
	for i := range boxes {
		if ctx.Err() != nil {
			return
		}
		if len(boxes[i].LastMessages) == 0 || !isDisplayable(&boxes[i].LastMessages[0]) {
			continue
		}
		msg := &boxes[i].LastMessages[0]
		m := a.convertMessage(ctx, mgr, msg, boxes[i].ID, self)
		a.mu.Lock()
		if ctx.Err() != nil {
			a.mu.Unlock()
			return
		}
		if e := a.chats[boxes[i].ID]; e != nil && e.lastMsgID == msg.ID {
			e.setPreview(m)
		}
		a.mu.Unlock()
		if i%20 == 19 {
			a.publishChats()
		}
	}
	a.publishChats()
}

// fillChatInfo sets names, pictures and LINE mute state of chat entries and
// returns the IDs of those it could fill; the others (LINE didn't answer)
// are left unchanged, see setDefaultName.
func (a *App) fillChatInfo(ctx context.Context, entries map[string]*chatEntry) map[string]bool {
	filled := make(map[string]bool, len(entries))
	var groups, rooms []string
	for id, e := range entries {
		switch {
		case isUserMID(id):
			a.mu.Lock()
			c, ok := a.contacts[id]
			a.mu.Unlock()
			if ok {
				e.Name, e.picture = c.name, c.picture
				filled[id] = true
			}
		case strings.HasPrefix(strings.ToLower(id), "c"):
			groups = append(groups, id)
		case strings.HasPrefix(strings.ToLower(id), "r"):
			rooms = append(rooms, id)
		}
	}
	for batch := range slices.Chunk(groups, chatFetchBatchSize) {
		res, err := callResult(a, ctx, func(c *line.Client) (*line.GetChatsResponse, error) {
			return c.GetChats(batch, false, false)
		})
		if err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to fetch group info")
			continue
		}
		for _, chat := range res.Chats {
			if e := entries[chat.ChatMid]; e != nil {
				e.Name, e.picture, e.MutedInLINE = chat.ChatName, chat.PicturePath, chat.NotificationDisabled
				filled[chat.ChatMid] = true
			}
		}
	}
	for _, id := range rooms {
		res, err := callResult(a, ctx, func(c *line.Client) ([]line.Room, error) {
			return c.GetRoomsV2([]string{id})
		})
		if err != nil || len(res) == 0 {
			continue
		}
		self := a.selfMid()
		var members []string
		for mid := range res[0].MemberMids {
			if mid != self {
				members = append(members, mid)
			}
		}
		sort.Strings(members)
		a.ensureContacts(ctx, members)
		var names []string
		for _, mid := range members[:min(len(members), 4)] {
			names = append(names, a.contactName(mid))
		}
		entries[id].Name = strings.Join(names, ", ")
		filled[id] = true
	}
	return filled
}

// setDefaultName names a chat whose name is unknown.
func setDefaultName(e *chatEntry) {
	if e.Name != "" && e.Name != "…" {
		return
	}
	if e.Group {
		e.Name = "Group"
	} else {
		e.Name = "Unknown user"
	}
}

// refreshChat refetches the name, picture and LINE mute state of one chat.
// If LINE doesn't answer, the chat keeps what it had.
func (a *App) refreshChat(ctx context.Context, chatID string) {
	if isUserMID(chatID) {
		// Refetch even if cached; a failure keeps the cached contact.
		a.fetchContacts(ctx, []string{chatID})
	}
	tmp := &chatEntry{Chat: Chat{ID: chatID, Group: isGroupMID(chatID)}}
	filled := a.fillChatInfo(ctx, map[string]*chatEntry{chatID: tmp})[chatID]
	a.mu.Lock()
	if ctx.Err() != nil {
		// The run ended meanwhile; this chat list may be a new session's.
		a.mu.Unlock()
		return
	}
	if e := a.chats[chatID]; e != nil {
		if filled {
			e.Name, e.picture, e.MutedInLINE = tmp.Name, tmp.picture, tmp.MutedInLINE
		}
		setDefaultName(e)
	}
	a.mu.Unlock()
	a.publishChats()
}

// ensureContacts fetches names and pictures of users not seen yet.
func (a *App) ensureContacts(ctx context.Context, mids []string) {
	a.mu.Lock()
	var pending []string
	for _, mid := range mids {
		if _, ok := a.contacts[mid]; !ok && !slices.Contains(pending, mid) {
			pending = append(pending, mid)
		}
	}
	a.mu.Unlock()
	a.fetchContacts(ctx, pending)
}

// fetchContacts fetches names and pictures of users (except the user) from
// LINE; on an error the cached ones are kept.
func (a *App) fetchContacts(ctx context.Context, mids []string) {
	self := a.selfMid()
	var pending []string
	for _, mid := range mids {
		if isUserMID(mid) && mid != self && !slices.Contains(pending, mid) {
			pending = append(pending, mid)
		}
	}
	for batch := range slices.Chunk(pending, contactFetchBatchSize) {
		res, err := callResult(a, ctx, func(c *line.Client) (*line.ContactsResponse, error) {
			return c.GetContactsV2(batch)
		})
		if err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to fetch contacts")
			continue
		}
		a.mu.Lock()
		for _, mid := range batch {
			c := contact{name: "Unknown user"}
			if w, ok := res.Contacts[mid]; ok {
				c = contact{name: w.Contact.EffectiveDisplayName(), picture: w.Contact.PicturePath}
				if c.name == "" {
					c.name = "Unknown user"
				}
			}
			a.contacts[mid] = c
		}
		a.mu.Unlock()
	}
}

func (a *App) contactName(mid string) string {
	name, _ := a.contactInfo(mid)
	return name
}

// contactInfo returns a user's display name and whether they have a picture.
func (a *App) contactInfo(mid string) (name string, hasPicture bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.contacts[mid]; ok {
		return c.name, validPicturePath(c.picture)
	}
	return "Unknown user", false
}

// setSender fills in the sender's name and picture flag of a message from someone else.
func (a *App) setSender(m *Message) {
	m.SenderName, m.SenderAvatar = a.contactInfo(m.From)
}

func messageTime(msg *line.Message) int64 {
	if t, err := msg.CreatedTime.Int64(); err == nil && t > 0 {
		return t
	}
	if t, err := msg.DeliveredTime.Int64(); err == nil && t > 0 {
		return t
	}
	return time.Now().UnixMilli()
}

// convertMessage decrypts a LINE message if needed and converts it for the UI.
func (a *App) convertMessage(ctx context.Context, mgr *e2ee.Manager, msg *line.Message, chatID, self string) Message {
	body, failed := msg.Text, false
	switch msg.ContentType {
	case contentText, contentLocation, contentImage, contentVideo, contentAudio, contentFile:
		body, failed = a.decryptBody(ctx, mgr, msg, chatID)
	}
	text, placeholder := messageText(msg, body, failed)
	m := Message{
		ID:          msg.ID,
		ChatID:      chatID,
		From:        msg.From,
		FromMe:      self != "" && msg.From == self,
		Time:        messageTime(msg),
		Text:        text,
		Placeholder: placeholder,
	}
	switch msg.ContentType {
	case contentImage, contentVideo, contentAudio, contentSticker, contentFile:
		// Media keys may be in the decrypted body or in the metadata.
		m.Media = a.mediaInfoFor(msg, body)
	case contentLocation:
		m.Location = locationOf(msg, body)
	case contentContact:
		m.Contact = contactOf(msg.ContentMetadata)
	}
	if isPostNotification(msg) {
		m.Post = postOf(msg.ContentMetadata)
	}
	m.ReplyTo = replyTarget(msg)
	if msg.ContentType == contentText && !m.Placeholder {
		m.Mentions = parseMentions(msg.ContentMetadata, utf16Len(m.Text))
		m.Emoji = inlineEmoji(body, msg.ContentMetadata, utf16Len(m.Text))
		m.MentionsMe = !m.FromMe && mentionsUser(m.Mentions, self)
		for i := range m.Mentions {
			m.Mentions[i].Me = m.Mentions[i].All || (self != "" && m.Mentions[i].MID == self)
		}
	}
	if msg.ContentMetadata["ORGCONTP"] == "CALL" {
		m.Call, m.Text = callInfo(msg.ContentMetadata, m.FromMe)
		m.Placeholder = false
	}
	if m.FromMe {
		m.SenderName = "You"
	}
	m.Reactions = a.convertReactions(msg.Reactions, self)
	return m
}

// Messages returns recent messages of a chat, fetching and decrypting them on
// first use.
func (a *App) Messages(ctx context.Context, chatID string) ([]Message, error) {
	a.mu.Lock()
	chat := a.chats[chatID]
	if chat == nil {
		a.mu.Unlock()
		return nil, errUnknownChat
	}
	if chat.loaded {
		out := slices.Clone(chat.messages)
		a.mu.Unlock()
		return out, nil
	}
	if chat.Invited {
		// Messages can be read only after joining.
		a.mu.Unlock()
		return []Message{}, nil
	}
	a.mu.Unlock()

	msgs, err := callResult(a, ctx, func(c *line.Client) ([]*line.Message, error) {
		return c.GetRecentMessagesV2(chatID, recentMessages)
	})
	if err != nil {
		return nil, err
	}
	out := a.convertBatch(ctx, chatID, msgs)

	a.mu.Lock()
	defer a.mu.Unlock()
	chat = a.chats[chatID]
	if chat == nil {
		return out, nil
	}
	if chat.loaded {
		return slices.Clone(chat.messages), nil
	}
	// Live messages that arrived while the chat was closed or while the
	// page was being fetched. They are the newest ones, so together with the
	// page they make one contiguous run.
	oldestFetched := int64(-1)
	if len(out) > 0 {
		oldestFetched = out[0].Time
	}
	for _, m := range chat.pending {
		if !containsMessage(out, m.ID) {
			out = appendMessage(out, m)
		}
	}
	chat.pending = nil
	chat.loaded, chat.messages = true, out
	// LINE may return fewer messages than asked for even when there are
	// older ones, so only an empty answer means the chat has no history.
	chat.older, chat.noMore = oldestCursor(msgs), len(msgs) == 0
	if len(out) > 0 && (oldestFetched < 0 || out[0].Time < oldestFetched) {
		// The cache starts with pending messages older than the page:
		// "Load earlier messages" goes on from there.
		chat.older, chat.noMore = messageCursor(out[0]), false
	}
	if n := len(out); n > 0 && out[n-1].Time >= chat.LastTime {
		chat.LastTime, chat.lastMsgID = out[n-1].Time, out[n-1].ID
		chat.setPreview(out[n-1])
	}
	return slices.Clone(out), nil
}

// validPicturePath accepts LINE profile picture paths like "/0hAbC...".
func validPicturePath(p string) bool {
	if len(p) < 2 || len(p) > 300 || p[0] != '/' || strings.Contains(p, "..") || strings.Contains(p, "//") {
		return false
	}
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/-_.", r)) {
			return false
		}
	}
	return true
}

// Avatar returns the picture of a chat, fetched from LINE's profile CDN.
func (a *App) Avatar(ctx context.Context, chatID string) ([]byte, string, error) {
	a.mu.Lock()
	var picture string
	if chat := a.chats[chatID]; chat != nil {
		picture = chat.picture
	}
	a.mu.Unlock()
	if !validPicturePath(picture) {
		return nil, "", errUnknownChat
	}
	return a.profilePicture(ctx, picture)
}

// UserAvatar returns the picture of a known user (e.g. a group member).
func (a *App) UserAvatar(ctx context.Context, mid string) ([]byte, string, error) {
	a.mu.Lock()
	c, ok := a.contacts[mid]
	a.mu.Unlock()
	if !ok || !validPicturePath(c.picture) {
		return nil, "", errUnknownChat
	}
	return a.profilePicture(ctx, c.picture)
}

func (a *App) profilePicture(ctx context.Context, picture string) ([]byte, string, error) {
	a.avatarMu.Lock()
	cached, ok := a.avatarCache[picture]
	a.avatarMu.Unlock()
	if ok {
		return cached.data, cached.contentType, nil
	}
	var data []byte
	var contentType string
	var err error
	for _, suffix := range []string{"/preview", ""} {
		u := url.URL{Scheme: "https", Host: "profile.line-scdn.net", Path: picture + suffix}
		data, contentType, err = a.fetchImage(ctx, u.String())
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, "", err
	}
	a.avatarMu.Lock()
	if len(a.avatarCache) >= maxAvatarCache {
		clear(a.avatarCache)
	}
	a.avatarCache[picture] = avatar{data: data, contentType: contentType}
	a.avatarMu.Unlock()
	return data, contentType, nil
}

func (a *App) fetchImage(ctx context.Context, u string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", line.UserAgent)
	resp, err := lineOnly(a.http).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("image request failed with status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAvatarBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxAvatarBytes {
		return nil, "", errors.New("avatar too large")
	}
	contentType := http.DetectContentType(data)
	if !strings.HasPrefix(contentType, "image/") {
		return nil, "", errors.New("avatar is not an image")
	}
	return data, contentType, nil
}

// convertBatch decrypts and converts messages fetched from LINE, oldest first.
func (a *App) convertBatch(ctx context.Context, chatID string, msgs []*line.Message) []Message {
	mgr, self := a.currentE2EE(), a.selfMid()
	var senders []string
	for _, m := range msgs {
		if m != nil && m.From != self {
			senders = append(senders, m.From)
		}
		if m != nil {
			for _, r := range m.Reactions {
				if r.FromUserMID != self && isUserMID(r.FromUserMID) {
					senders = append(senders, r.FromUserMID)
				}
			}
		}
	}
	a.ensureContacts(ctx, senders)
	out := make([]Message, 0, len(msgs))
	for _, msg := range msgs {
		if msg == nil || !isDisplayable(msg) {
			continue
		}
		m := a.convertMessage(ctx, mgr, msg, chatID, self)
		if !m.FromMe {
			a.setSender(&m)
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	return out
}

// oldestCursor returns the paging cursor of the oldest message (including
// ones that aren't shown), as the connector's lineMessageIDWrapper does.
func oldestCursor(msgs []*line.Message) *line.MessageIDWrapper {
	var oldest *line.Message
	for _, m := range msgs {
		if m != nil && m.ID != "" && (oldest == nil || messageTime(m) < messageTime(oldest)) {
			oldest = m
		}
	}
	if oldest == nil {
		return nil
	}
	t := oldest.DeliveredTime
	if t == "" {
		t = oldest.CreatedTime
	}
	return &line.MessageIDWrapper{DeliveredTime: t, MessageID: oldest.ID}
}

// isBefore reports whether cursor c is older than cursor d.
func isBefore(c, d *line.MessageIDWrapper) bool {
	ct, err1 := c.DeliveredTime.Int64()
	dt, err2 := d.DeliveredTime.Int64()
	return err1 == nil && err2 == nil && ct < dt
}

// OlderMessages loads up to olderPageSize messages before the oldest one
// loaded so far. hasMore is false once the start of the chat is reached.
func (a *App) OlderMessages(ctx context.Context, chatID string) (msgs []Message, hasMore bool, err error) {
	a.mu.Lock()
	chat := a.chats[chatID]
	if chat == nil || !chat.loaded {
		a.mu.Unlock()
		return nil, false, errUnknownChat
	}
	if chat.noMore || chat.older == nil {
		a.mu.Unlock()
		return nil, false, nil
	}
	start := *chat.older
	end := start
	seen := make(map[string]bool, len(chat.messages)+1)
	for _, m := range chat.messages {
		seen[m.ID] = true
	}
	a.mu.Unlock()

	// A page may hold only messages that aren't shown (system messages,
	// calls events…); then fetch the next one, a few pages at most.
	var out []Message
	noMore := false
	for pages := 0; pages < 4 && len(out) == 0 && !noMore; pages++ {
		page, err := callResult(a, ctx, func(c *line.Client) ([]*line.Message, error) {
			return c.GetPreviousMessagesV2WithRequest(ctx, chatID, end, olderPageSize)
		})
		if err != nil {
			if pages > 0 {
				break
			}
			return nil, false, err
		}
		// The page includes the cursor message itself.
		var batch, others []*line.Message
		for _, m := range page {
			switch {
			case m == nil || m.ID == end.MessageID:
			case seen[m.ID]:
				others = append(others, m)
			default:
				seen[m.ID] = true
				batch = append(batch, m)
			}
		}
		if len(batch) == 0 {
			// Only messages that are cached already (e.g. live ones that
			// came before the first load): go on behind them. Only an
			// empty page is the start of the chat.
			if c := oldestCursor(others); c != nil && isBefore(c, &end) {
				end = *c
				continue
			}
			noMore = true
			break
		}
		out = append(a.convertBatch(ctx, chatID, batch), out...)
		c := oldestCursor(batch)
		if c == nil {
			noMore = true
			break
		}
		end = *c
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	chat = a.chats[chatID]
	if chat == nil {
		return out, false, nil
	}
	if !chat.loaded || chat.older == nil || *chat.older != start {
		// Another request for this chat (a second client, or the UI after
		// switching chats) moved the cursor meanwhile, or the cache was
		// trimmed: don't add this page to the cache a second time or
		// behind a gap.
		return out, !noMore, nil
	}
	if end != start {
		chat.older = &end
	}
	chat.noMore = noMore
	chat.messages = append(slices.Clone(out), chat.messages...)
	return out, !chat.noMore, nil
}
