package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"
)

const maxTextLength = 10000

// outgoing is the encryption decision for one message being sent.
type outgoing struct {
	chatID, self string
	group, plain bool
	mgr          *e2ee.Manager
	peerRaw      int
	peerPub      string
}

// prepareOutgoing decides whether a message to chatID is end-to-end
// encrypted: not when the account, the peer or the group has Letter Sealing
// off. It mirrors the connector's HandleMatrixMessage.
func (a *App) prepareOutgoing(ctx context.Context, chatID string) (*outgoing, error) {
	a.mu.Lock()
	known := a.chats[chatID] != nil
	a.mu.Unlock()
	if !known {
		return nil, errUnknownChat
	}
	o := &outgoing{chatID: chatID, self: a.selfMid(), mgr: a.currentE2EE(), group: isGroupMID(chatID)}
	if o.self == "" {
		return nil, errNotLoggedIn
	}
	o.plain = a.noE2EE()
	if !o.plain && o.mgr == nil {
		return nil, errors.New("LINE encryption is not ready yet")
	}
	if !o.plain {
		if o.group {
			o.plain = a.isGroupNoE2EE(chatID)
		} else {
			var err error
			o.peerRaw, o.peerPub, err = a.ensurePeerKey(ctx, o.mgr, chatID)
			if line.IsNoUsableE2EEPublicKey(err) {
				o.plain = true
			} else if err != nil {
				return nil, fmt.Errorf("failed to get peer key: %w", err)
			}
		}
	}
	if !o.plain && o.group {
		err := a.fetchGroupKey(ctx, o.mgr, chatID, 0)
		switch {
		case err == nil:
		case line.IsMemberSettingsOff(err) || line.IsNoUsableE2EEGroupKey(err):
			// A member has Letter Sealing off, so the group isn't encrypted.
			a.markGroupNoE2EE(chatID)
			o.plain = true
		case errors.Is(err, line.ErrGroupKeyNotFound):
			// Nobody has sent an encrypted message here yet: create the
			// group key, as the connector and the LINE apps do.
			if err := a.registerAndFetchGroupKey(ctx, o.mgr, chatID); err != nil {
				if !line.IsMemberSettingsOff(err) && !line.IsNoUsableE2EEGroupKey(err) {
					return nil, err
				}
				// A member can't use Letter Sealing: send plain, like the connector.
				a.markGroupNoE2EE(chatID)
				o.plain = true
			}
		default:
			return nil, fmt.Errorf("failed to get group key: %w", err)
		}
	}
	return o, nil
}

// encrypt encrypts an E2EE payload ({"text":…} or a media payload).
func (o *outgoing) encrypt(contentType int, payload []byte) ([]string, error) {
	if o.group {
		return o.mgr.EncryptGroupMessageRaw(o.chatID, o.self, contentType, payload)
	}
	myRaw, myKeyID, err := o.mgr.MyKeyIDs()
	if err != nil {
		return nil, fmt.Errorf("missing own E2EE key: %w", err)
	}
	return o.mgr.EncryptMessageV2Raw(o.chatID, o.self, myKeyID, o.peerPub, myRaw, o.peerRaw, contentType, payload)
}

func setChunks(msg *line.Message, chunks []string) {
	msg.Chunks = chunks
	msg.ContentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(chunks))
}

// newOutgoingMessage returns a LINE message from self to the chat.
func (o *outgoing) newMessage(contentType int, now int64) *line.Message {
	return &line.Message{
		ID:              fmt.Sprintf("local-%d", now),
		From:            o.self,
		To:              o.chatID,
		ToType:          toTypeFor(o.chatID),
		CreatedTime:     json.Number(strconv.FormatInt(now, 10)),
		ContentType:     contentType,
		HasContent:      contentType != contentText && contentType != contentLocation,
		ContentMetadata: map[string]string{},
	}
}

// deliver sends msg (already encrypted unless o.plain). When a 1:1 peer
// rotated their key, it renegotiates and retries once with payload
// re-encrypted.
func (a *App) deliver(ctx context.Context, o *outgoing, msg *line.Message, payload []byte) (*line.Message, error) {
	send := func() (*line.Message, error) {
		seq := a.nextReqSeq(true)
		return callResult(a, ctx, func(c *line.Client) (*line.Message, error) {
			return c.SendMessage(seq, msg)
		})
	}
	sent, err := send()
	if err != nil && o.group && !o.plain && line.IsGroupKeyNotRegisteredError(err) {
		// LINE wants a (new) group key: register one, re-encrypt, retry once.
		a.log.Info().Msg("Group key not registered; registering one and sending again")
		if errReg := a.registerAndFetchGroupKey(ctx, o.mgr, o.chatID); errReg == nil {
			if chunks, errEnc := o.encrypt(msg.ContentType, payload); errEnc == nil {
				setChunks(msg, chunks)
				sent, err = send()
			}
		} else {
			err = errors.Join(err, errReg)
		}
	}
	if err != nil && !o.group && !o.plain && line.IsE2EEReceiverKeyRejected(err) {
		a.forgetPeerKey(o.chatID, o.peerRaw)
		newRaw, newPub, errPeer := a.ensurePeerKey(ctx, o.mgr, o.chatID)
		if errPeer == nil && newRaw != o.peerRaw {
			o.peerRaw, o.peerPub = newRaw, newPub
			chunks, errEnc := o.encrypt(msg.ContentType, payload)
			if errEnc == nil {
				setChunks(msg, chunks)
				sent, err = send()
			}
		}
	}
	return sent, err
}

// sentMessage builds the UI message for something just sent.
func sentMessage(o *outgoing, msg, sent *line.Message, now int64) Message {
	m := Message{ID: msg.ID, ChatID: o.chatID, From: o.self, SenderName: "You", FromMe: true, Time: now}
	if sent != nil && sent.ID != "" {
		m.ID = sent.ID
		if t, err := sent.CreatedTime.Int64(); err == nil && t > 0 {
			m.Time = t
		}
	}
	return m
}

// recordSent adds a message the user sent to its chat and updates the list.
// Like ingest, it becomes the chat's last message (and clears the unread
// count) only if nothing newer arrived while it was being sent.
func (a *App) recordSent(m Message) {
	a.mu.Lock()
	latest := true
	if chat := a.chats[m.ChatID]; chat != nil {
		chat.addLive(m)
		a.ingestSeq++
		chat.seq = a.ingestSeq
		latest = m.Time >= chat.LastTime || chat.lastMsgID == ""
		if latest {
			chat.LastTime, chat.lastMsgID = m.Time, m.ID
			chat.setPreview(m)
			chat.readSeq = chat.seq
		}
	}
	a.mu.Unlock()
	if latest {
		a.unread.Clear(m.ChatID)
	}
	a.publishUnread()
	a.publishChats()
}

// Send sends a text message, end-to-end encrypted unless the account, the
// peer or the group has Letter Sealing off. It mirrors the text path of the
// connector's HandleMatrixMessage.
//
// replyTo, if not empty, is the ID of the message this one replies to. If
// LINE can't find it, the message is sent again without the reply, like the
// connector does.
//
// mentions are "@Name" ranges in text (UTF-16 offsets), sent as LINE's
// MENTION metadata so the mentioned people get notified.
//
// emoji are LINE emoji from the user's packs, each standing for a range of
// text (UTF-16 offsets, usually its "(alt)" text). They are sent as the
// connector's sticon_send.go sends them: REPLACE (sticon resources) in the
// encrypted payload, or in the metadata of a plain message, and
// STICON_OWNERSHIP (the packs) in the metadata.
func (a *App) Send(ctx context.Context, chatID, text, replyTo string, mentions []Mention, emoji []InlineEmoji) (*Message, error) {
	if replyTo != "" && !validMessageID(replyTo) {
		return nil, errors.New("invalid reply target")
	}
	text = strings.TrimRight(text, " \t\r\n")
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("empty message")
	}
	if len([]rune(text)) > maxTextLength {
		return nil, fmt.Errorf("message is longer than %d characters", maxTextLength)
	}
	mentionMeta, err := mentionMetadata(text, mentions)
	if err != nil {
		return nil, err
	}
	spans, err := checkEmojiSpans(text, emoji, mentions)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	known := a.chats[chatID] != nil
	a.mu.Unlock()
	if !known {
		return nil, errUnknownChat
	}
	replace, ownership, err := sticonMetadata(spans, func(product, id string) (*emojiPack, error) {
		return a.findEmoji(ctx, product, id)
	})
	if err != nil {
		return nil, err
	}
	o, err := a.prepareOutgoing(ctx, chatID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UnixMilli()
	msg := o.newMessage(contentText, now)
	if mentionMeta != "" {
		msg.ContentMetadata["MENTION"] = mentionMeta
	}
	if ownership != "" {
		msg.ContentMetadata["STICON_OWNERSHIP"] = ownership
	}
	var payload []byte
	if o.plain {
		msg.Text = text
		if replace != nil {
			msg.ContentMetadata["REPLACE"] = string(replace)
		}
	} else {
		if payload, err = textPayload(text, replace); err != nil {
			return nil, err
		}
		chunks, err := o.encrypt(contentText, payload)
		if err != nil {
			return nil, fmt.Errorf("encrypt failed: %w", err)
		}
		setChunks(msg, chunks)
	}
	if replyTo != "" {
		msg.RelatedMessageID = replyTo
		msg.MessageRelationType = messageRelationReply
		msg.RelatedMessageServiceCode = 1
	}
	sent, err := a.deliver(ctx, o, msg, payload)
	if err != nil && replyTo != "" && line.IsTalkExceptionNotFound(err) {
		a.log.Warn().Msg("LINE could not find the replied-to message; sending without the reply")
		msg.RelatedMessageID, msg.MessageRelationType, msg.RelatedMessageServiceCode = "", 0, 0
		replyTo = ""
		sent, err = a.deliver(ctx, o, msg, payload)
	}
	if err != nil && len(spans) > 0 && line.IsSticonNotOwned(err) {
		return nil, errors.New("LINE says you don't own one of these LINE emoji, so the message wasn't sent")
	}
	if err != nil {
		return nil, fmt.Errorf("send failed: %w", err)
	}
	m := sentMessage(o, msg, sent, now)
	m.Text = text
	m.ReplyTo = replyTo
	if mentionMeta != "" {
		m.Mentions = parseMentions(msg.ContentMetadata, utf16Len(text))
	}
	m.Emoji = spans
	a.recordSent(m)
	return &m, nil
}

// textPayload is the E2EE payload of a text message: {"text":…}, with the
// LINE emoji (REPLACE) inside it, as the connector sends it.
func textPayload(text string, replace json.RawMessage) ([]byte, error) {
	body := map[string]any{"text": text}
	if replace != nil {
		body["REPLACE"] = replace
	}
	return json.Marshal(body)
}

// MarkRead tells LINE the chat was read up to its latest message.
func (a *App) MarkRead(ctx context.Context, chatID string) error {
	a.mu.Lock()
	chat := a.chats[chatID]
	if chat == nil {
		a.mu.Unlock()
		return errUnknownChat
	}
	last, checked := chat.lastMsgID, chat.checkedID
	a.mu.Unlock()
	if last == "" || strings.HasPrefix(last, "local-") || (last == checked && a.unread.Get(chatID) == 0) {
		return nil
	}
	seq := a.nextReqSeq(false)
	if err := a.call(ctx, func(c *line.Client) error {
		return c.SendChatChecked(seq, chatID, last)
	}); err != nil {
		return err
	}
	a.mu.Lock()
	if chat := a.chats[chatID]; chat != nil {
		chat.checkedID = last
		a.markReadLocked(chat)
	}
	a.mu.Unlock()
	if a.unread.Clear(chatID) {
		a.publishUnread()
		a.publishChats()
	}
	return nil
}
