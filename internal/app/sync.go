package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

// Timings from the connector (pkg/connector/sync.go).
const (
	sseReconnectDelay      = 3 * time.Second
	maxReconnectDelay      = 5 * time.Minute
	opRevisionSaveInterval = 30 * time.Second
	maxResumeRevisionAge   = 5 * time.Minute
	maxResumeClockSkew     = time.Minute
)

var (
	errSSEReconnect = errors.New("SSE reconnect requested")
	errSSEResync    = errors.New("SSE resync with new revision")
	errSSEStop      = errors.New("SSE session ended")
)

type backoff struct{ delay time.Duration }

func (b *backoff) next() time.Duration {
	b.delay = min(max(b.delay*2, sseReconnectDelay), maxReconnectDelay)
	half := b.delay / 2
	return half + rand.N(half+1)
}

func (b *backoff) reset() { b.delay = 0 }

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// runSession connects the session: verify the token, set up E2EE, load the
// chat list and follow the operation stream until the run is stopped.
func (a *App) runSession(r *run) {
	ctx := r.ctx
	var retry backoff
	for {
		profile, err := callResult(a, ctx, func(c *line.Client) (*line.Profile, error) {
			return c.GetProfileContext(ctx)
		})
		if err == nil {
			a.mu.Lock()
			if a.sess != nil && profile.DisplayName != "" && a.sess.Name != profile.DisplayName {
				a.sess.Name = profile.DisplayName
				a.saveLocked()
			}
			a.mu.Unlock()
			break
		}
		if ctx.Err() != nil || errors.Is(err, errSessionEnded) || errors.Is(err, errNotLoggedIn) {
			return
		}
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Connecting to LINE failed, retrying")
		if !sleepCtx(ctx, retry.next()) {
			return
		}
	}
	a.publishStatus()

	// The Chrome extension session turns off phone notifications by default;
	// turn them back on like the connector does (best effort).
	off := false
	if err := a.call(ctx, func(c *line.Client) error {
		return c.UpdateSettingsAttributes2Context(ctx, a.nextReqSeq(false), []int{line.SettingsAttributeNotificationDisabledWithSub},
			line.Settings{NotificationDisabledWithSub: &off})
	}); err != nil && ctx.Err() == nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to keep phone notifications enabled")
	}

	mgr, err := a.setupE2EE(ctx)
	if err != nil {
		a.log.Error().Str("error", sanitizeError(err)).Msg("Failed to start E2EE")
		a.setNotice("LINE encryption failed to start: " + sanitizeError(err))
		return
	}
	defer func() {
		a.mu.Lock()
		if a.e2ee == mgr {
			a.e2ee = nil
		}
		a.mu.Unlock()
		r.bg.Wait() // helpers of this run may still use the manager
		mgr.Close()
	}()

	rev, ok := a.seedRevision(ctx)
	if !ok {
		return
	}
	if err := a.loadChats(ctx, r, mgr); err != nil && ctx.Err() == nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Loading chats failed")
	}
	a.pollLoop(r, mgr, rev)
}

// setupE2EE creates the crypto manager and loads the saved keys
// (connector: startSession).
func (a *App) setupE2EE(ctx context.Context) (*e2ee.Manager, error) {
	mgr, err := e2ee.NewManager()
	if err != nil {
		return nil, err
	}
	ei3, err := callResult(a, ctx, func(c *line.Client) (*line.EncryptedIdentityV3, error) {
		return c.GetEncryptedIdentityV3()
	})
	if err != nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to fetch EncryptedIdentityV3")
	} else if err := mgr.InitStorage(ei3.WrappedNonce, ei3.KDFParameter1, ei3.KDFParameter2); err != nil {
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to init E2EE storage key")
	}
	a.mu.Lock()
	var keys map[string]string
	noE2EE := false
	if a.sess != nil {
		keys, noE2EE = a.sess.ExportedKeyMap, a.sess.NoE2EE
	}
	a.mu.Unlock()
	if len(keys) > 0 {
		if err := mgr.LoadMyKeyFromExportedMap(keys); err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to load E2EE keys")
		}
	}
	_, _, keyErr := mgr.MyKeyIDs()
	if isTerminalCryptoError(keyErr) {
		mgr.Close()
		return nil, keyErr
	}
	if keyErr != nil && !noE2EE {
		a.setNotice(noticeMissingKeys)
	}
	a.mu.Lock()
	a.e2ee = mgr
	a.mu.Unlock()
	return mgr, nil
}

// seedRevision picks the operation revision to resume from. Like the
// connector, a saved revision is only resumed if it is recent; otherwise the
// chat list reload covers the gap.
func (a *App) seedRevision(ctx context.Context) (int64, bool) {
	a.mu.Lock()
	var saved, savedAt int64
	if a.sess != nil {
		saved, savedAt = a.sess.Revision, a.sess.RevisionAt
	}
	a.mu.Unlock()
	age := time.Since(time.UnixMilli(savedAt))
	if saved > 0 && savedAt > 0 && age <= maxResumeRevisionAge && age >= -maxResumeClockSkew {
		return saved, true
	}
	rev, err := callResult(a, ctx, func(c *line.Client) (int64, error) {
		return c.GetLastOpRevisionContext(ctx)
	})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, errSessionEnded) {
			return 0, false
		}
		a.log.Warn().Str("error", sanitizeError(err)).Msg("Failed to get last op revision")
		return 0, true
	}
	return rev, true
}

// saveRevision persists the operation revision if r is still current.
func (a *App) saveRevision(r *run, rev int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if (a.run != r && a.run != nil) || a.sess == nil || !a.sess.LoggedIn() || rev <= 0 {
		return
	}
	a.sess.Revision = rev
	a.sess.RevisionAt = time.Now().UnixMilli()
	a.saveLocked()
}

// pollLoop follows LINE's operation stream (ListenSSE) and reconnects with
// backoff, mirroring the connector's pollLoopFrom.
func (a *App) pollLoop(r *run, mgr *e2ee.Manager, rev int64) {
	ctx := r.ctx
	savedRev := int64(-1)
	var savedAt time.Time
	save := func(force bool) {
		if rev == savedRev || (!force && time.Since(savedAt) < opRevisionSaveInterval) {
			return
		}
		a.saveRevision(r, rev)
		savedRev, savedAt = rev, time.Now()
	}
	save(true)
	defer save(true)

	var retry, requested backoff
	rejectedRev := int64(-1)
	var reseededAt time.Time
	for ctx.Err() == nil {
		token := a.token()
		if token == "" {
			return
		}
		client := newClient(token)
		listenCtx, cancelListen := context.WithCancelCause(ctx)
		handler := func(eventType, data string) {
			retry.reset()
			if eventType != line.SSEEventOpen && eventType != "reconnect" && eventType != "talkException" {
				requested.reset()
			}
			switch eventType {
			case line.SSEEventOpen:
				a.setConnected(true)
			case "ping", "connInfoRevision":
			case "reconnect":
				cancelListen(errSSEReconnect)
			case "talkException":
				err := line.NewSSETalkException(data)
				a.log.Warn().Str("error", sanitizeError(err)).Msg("talkException on the operation stream")
				if line.IsAuthError(err) {
					if errRecover := a.recoverAuth(ctx, token, err); errors.Is(errRecover, errSessionEnded) {
						cancelListen(errSSEStop)
						return
					}
					cancelListen(errSSEReconnect)
					return
				}
				// A repeat at the same revision means LINE rejects it, so
				// re-seed instead of retrying it forever.
				if rejectedRev != rev || time.Since(reseededAt) < maxReconnectDelay {
					rejectedRev = rev
				} else if newRev, err := client.GetLastOpRevisionContext(ctx); err == nil && newRev > 0 && newRev != rev {
					rev, reseededAt = newRev, time.Now()
					save(true)
					a.reloadChatsAsync(r, mgr)
				}
				cancelListen(errSSEReconnect)
			case "fullSync":
				var payload struct {
					NextRevision string `json:"nextRevision"`
				}
				var newRev int64
				if json.Unmarshal([]byte(data), &payload) == nil && payload.NextRevision != "" {
					newRev, _ = strconv.ParseInt(payload.NextRevision, 10, 64)
				}
				if newRev <= 0 {
					newRev, _ = client.GetLastOpRevisionContext(ctx)
				}
				a.reloadChatsAsync(r, mgr)
				if newRev > 0 && newRev != rev {
					rev = newRev
					save(true)
					cancelListen(errSSEResync)
				}
			case "operation":
				var op line.Operation
				if err := json.Unmarshal([]byte(data), &op); err != nil {
					a.log.Warn().Msg("Failed to parse operation")
					return
				}
				if opRev, err := op.Revision.Int64(); err == nil && opRev > rev {
					rev = opRev
				}
				a.handleOperation(ctx, r, mgr, op)
				save(false)
			default:
				a.log.Debug().Str("event_type", eventType).Msg("Unhandled SSE event")
			}
		}
		err := client.ListenSSE(listenCtx, rev, handler)
		cause := context.Cause(listenCtx)
		cancelListen(nil)
		switch {
		case ctx.Err() != nil || errors.Is(cause, errSSEStop):
			return
		case errors.Is(cause, errSSEResync):
			continue
		case errors.Is(cause, errSSEReconnect):
			sleepCtx(ctx, requested.next())
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("Operation stream disconnected")
			a.setConnected(false)
			if line.IsSSEIdleTimeout(err) {
				// Probe the session; the call recovers the token if needed.
				_, err = callResult(a, ctx, func(c *line.Client) (int64, error) {
					return c.GetLastOpRevisionContext(ctx)
				})
			}
			if line.IsAuthError(err) {
				_ = a.recoverAuth(ctx, token, err)
			}
			if errors.Is(err, errSessionEnded) || a.token() == "" {
				return
			}
		}
		sleepCtx(ctx, retry.next())
	}
}

// handleOperation applies one operation from the stream.
func (a *App) handleOperation(ctx context.Context, r *run, mgr *e2ee.Manager, op line.Operation) {
	switch op.Type {
	case opSendMessage, opReceiveMessage, opSendContent:
		msg := op.Message
		if msg == nil {
			return
		}
		media := isOBSMedia(msg.ContentType)
		if (op.Type == opSendMessage && media) || (op.Type == opSendContent && !media) {
			return // the connector's rule: media arrives as SendContent
		}
		if op.Type == opSendMessage && a.consumeReqSeq(op.ReqSeq) {
			return // our own send, already shown
		}
		if !isDisplayable(msg) {
			return
		}
		a.ingest(ctx, r, mgr, msg, op.Type)
	case opSendChatChecked:
		// The user read the chat, here or on another device. A replayed read
		// of an older message (when resuming a saved revision) must not
		// clear messages that came after it.
		a.mu.Lock()
		stale := false
		chat := a.chats[op.Param1]
		if chat != nil && op.Param2 != "" && chat.lastMsgID != "" && op.Param2 != chat.lastMsgID {
			if t, err := op.CreatedTime.Int64(); err == nil && t > 0 && t < chat.LastTime {
				stale = true
			}
		}
		if chat != nil && !stale {
			a.markReadLocked(chat)
		}
		a.mu.Unlock()
		if !stale && a.unread.Clear(op.Param1) {
			a.publishUnread()
			a.publishChats()
		}
	case opUnsendLocal, opUnsendRemote:
		a.removeMessage(op.Param1, op.Param2, op.Type == opUnsendRemote)
	case opChatUpdate, opChatUpdate2:
		r.bg.Go(func() { a.refreshChat(r.ctx, op.Param1) })
	case opReactionSelf, opReactionOther:
		a.handleReactionOp(ctx, op)
	case opInviteIntoChat, opNotifiedInviteIntoChat:
		a.handleInviteOp(r, op)
	case opAcceptChatInvitation:
		a.joinedChat(op.Param1)
		r.bg.Go(func() { a.refreshChat(r.ctx, op.Param1) })
	case opRejectChatInvitation:
		a.dropChat(op.Param1)
	case opCancelInvitation:
		// Someone else's cancelled invitation doesn't change the chat list.
		if op.Param3 != "" && op.Param3 == a.selfMid() {
			a.dropChat(op.Param1)
		}
	case opDeleteSelfFromChat:
		a.dropChat(op.Param1)
	case opReadReceipt:
		a.handleReadOp(op)
	}
}

// ingest adds a live message to its chat, updates the unread count and tells
// the browser whether to show a notification.
func (a *App) ingest(ctx context.Context, r *run, mgr *e2ee.Manager, msg *line.Message, opType int) {
	self := a.selfMid()
	chatID := chatIDForMessage(msg, opType, self)
	fromMe := isOwnMessageOp(opType) || msg.From == self
	m := a.convertMessage(ctx, mgr, msg, chatID, self)
	if !fromMe {
		a.ensureContacts(ctx, []string{msg.From})
		a.setSender(&m)
	}

	a.mu.Lock()
	chat := a.chats[chatID]
	isNewChat := chat == nil
	if isNewChat {
		chat = &chatEntry{Chat: Chat{ID: chatID, Name: "…", Group: isGroupMID(chatID)}}
		a.chats[chatID] = chat
	}
	isNew := m.Time > chat.LastTime
	// An own message clears the unread count only if nothing newer is
	// known: a replayed older reply (when resuming a saved revision) must
	// not clear messages that came after it.
	clearUnread := fromMe && m.Time >= chat.LastTime
	chat.addLive(m)
	a.ingestSeq++
	chat.seq = a.ingestSeq
	if clearUnread {
		chat.readSeq = chat.seq
	}
	if isNew || chat.lastMsgID == "" {
		chat.LastTime = max(chat.LastTime, m.Time)
		chat.setPreview(m)
		chat.lastMsgID = m.ID
	}
	chatName, group := chat.Name, chat.Group
	muted := chat.MutedInLINE || a.mutedLocallyLocked(chatID)
	a.mu.Unlock()
	if isNewChat {
		r.bg.Go(func() { a.refreshChat(r.ctx, chatID) })
	}

	if clearUnread {
		a.unread.Clear(chatID)
	} else if !fromMe && isNew {
		a.unread.Add(chatID, 1)
		if m.MentionsMe {
			a.mu.Lock()
			if chat := a.chats[chatID]; chat != nil {
				chat.Mentioned = true
			}
			a.mu.Unlock()
		}
	}
	a.hub.Publish(Event{Type: EventMessage, Chat: chatID, ChatName: chatName, Group: group, Message: &m, Notify: isNew && !fromMe && (!muted || m.MentionsMe)})
	a.publishUnread()
	a.publishChats()
}

// markReadLocked records that chat was read now, so that a chat list reload
// that is running takes its unread count from the live one.
func (a *App) markReadLocked(chat *chatEntry) {
	a.ingestSeq++
	chat.readSeq = a.ingestSeq
}

// removeMessage drops an unsent message: from the chat, from the chat list
// preview if it was the last message, from the unread count if someone else
// unsent (byOther) their newest message, and from the media cache.
func (a *App) removeMessage(chatID, msgID string, byOther bool) {
	a.mu.Lock()
	wasLast := false
	if chat := a.chats[chatID]; chat != nil {
		for i, m := range chat.messages {
			if m.ID == msgID {
				chat.messages = append(chat.messages[:i:i], chat.messages[i+1:]...)
				break
			}
		}
		chat.pending = slices.DeleteFunc(chat.pending, func(m Message) bool { return m.ID == msgID })
		if chat.lastMsgID == msgID {
			// Show the previous message, if it is known, instead.
			wasLast = true
			chat.Preview, chat.PreviewSticker, chat.PreviewEmoji = "", "", nil
			prev := chat.messages
			if !chat.loaded {
				prev = chat.pending
			}
			if n := len(prev); n > 0 {
				chat.setPreview(prev[n-1])
				chat.lastMsgID = prev[n-1].ID
			}
		}
	}
	a.mu.Unlock()
	a.media.forget(msgID)
	if wasLast && byOther && a.unread.Get(chatID) > 0 {
		// The newest message is unread if any message is.
		a.unread.Add(chatID, -1)
		a.publishUnread()
	}
	a.publishChats()
	a.hub.Publish(Event{Type: EventUnsend, Chat: chatID, ID: msgID})
}

// nextReqSeq returns a request sequence number; tracked ones are recognized
// when LINE echoes them back on the operation stream.
func (a *App) nextReqSeq(track bool) int64 {
	a.reqMu.Lock()
	defer a.reqMu.Unlock()
	seq := int(time.Now().UnixMilli() % 1_000_000_000)
	for {
		if _, used := a.sentReqSeqs[seq]; !used {
			break
		}
		seq = (seq + 1) % 1_000_000_000
	}
	for s, at := range a.sentReqSeqs {
		if time.Since(at) > 10*time.Minute {
			delete(a.sentReqSeqs, s)
		}
	}
	if track {
		a.sentReqSeqs[seq] = time.Now()
	}
	return int64(seq)
}

func (a *App) consumeReqSeq(seq int) bool {
	a.reqMu.Lock()
	defer a.reqMu.Unlock()
	if _, ok := a.sentReqSeqs[seq]; ok {
		delete(a.sentReqSeqs, seq)
		return true
	}
	return false
}

func containsMessage(msgs []Message, id string) bool {
	for _, m := range msgs {
		if m.ID == id {
			return true
		}
	}
	return false
}

// addLive adds a live message (received, or sent here) to the chat. If the
// chat isn't loaded yet it goes to pending (the newest maxCachedMessages), so
// that the first load has them. If adding it trims the oldest cached
// messages, the paging cursor moves to the new oldest one, so that "Load
// earlier messages" fetches the trimmed ones again.
func (c *chatEntry) addLive(m Message) {
	switch {
	case c.loaded:
		if containsMessage(c.messages, m.ID) {
			return
		}
		n := len(c.messages)
		c.messages = appendMessage(c.messages, m)
		if len(c.messages) <= n && len(c.messages) > 0 {
			c.older, c.noMore = messageCursor(c.messages[0]), false
		}
	case !containsMessage(c.pending, m.ID):
		c.pending = appendMessage(c.pending, m)
	}
}

// messageCursor is a paging cursor for loading the messages before m.
func messageCursor(m Message) *line.MessageIDWrapper {
	return &line.MessageIDWrapper{DeliveredTime: json.Number(strconv.FormatInt(m.Time, 10)), MessageID: m.ID}
}

// appendMessage inserts m in time order and caps the cache size.
func appendMessage(msgs []Message, m Message) []Message {
	i := len(msgs)
	for i > 0 && msgs[i-1].Time > m.Time {
		i--
	}
	msgs = append(msgs, Message{})
	copy(msgs[i+1:], msgs[i:])
	msgs[i] = m
	if len(msgs) > maxCachedMessages {
		msgs = msgs[len(msgs)-maxCachedMessages:]
	}
	return msgs
}

// setPreview shows message m as the chat's last message in the chat list.
func (c *Chat) setPreview(m Message) {
	c.Preview, c.PreviewSticker = previewText(m), ""
	c.PreviewEmoji = previewEmoji(m)
	if m.Media != nil && m.Media.Kind == "sticker" {
		c.PreviewSticker = m.ID
	}
}

// previewEmoji moves m's LINE emoji to their place in the chat list's
// preview (previewText: perhaps after "You: ", cut after 80 characters),
// dropping those that were cut off.
func previewEmoji(m Message) []InlineEmoji {
	if len(m.Emoji) == 0 {
		return nil
	}
	shift := 0
	if m.FromMe {
		shift = utf16Len("You: ")
	}
	kept := m.Text
	if r := []rune(kept); len(r) > previewLen {
		kept = string(r[:previewLen])
	}
	limit := utf16Len(kept)
	var out []InlineEmoji
	for _, e := range m.Emoji {
		if e.End <= limit {
			e.Start += shift
			e.End += shift
			out = append(out, e)
		}
	}
	return out
}

// previewLen is how many characters of a message the chat list shows.
const previewLen = 80

func previewText(m Message) string {
	text := m.Text
	if p := m.Post; p != nil {
		// "Post: <its start>" rather than "[Post]".
		text = map[string]string{"note": "Note", "album": "Album"}[p.Kind]
		if text == "" {
			text = "Post"
		}
		if t := cmp.Or(p.Title, p.Text); t != "" {
			text += ": " + strings.Join(strings.Fields(t), " ")
		}
	}
	if len([]rune(text)) > previewLen {
		text = string([]rune(text)[:previewLen]) + "…"
	}
	if m.FromMe {
		return "You: " + text
	}
	return text
}
