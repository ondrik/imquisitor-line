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

// Send sends a text message, end-to-end encrypted unless the account, the
// peer or the group has Letter Sealing off. It mirrors the text path of the
// connector's HandleMatrixMessage.
func (a *App) Send(ctx context.Context, chatID, text string) (*Message, error) {
	text = strings.TrimRight(text, " \t\r\n")
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("empty message")
	}
	if len([]rune(text)) > maxTextLength {
		return nil, fmt.Errorf("message is longer than %d characters", maxTextLength)
	}
	a.mu.Lock()
	known := a.chats[chatID] != nil
	a.mu.Unlock()
	if !known {
		return nil, errUnknownChat
	}
	self := a.selfMid()
	if self == "" {
		return nil, errNotLoggedIn
	}
	mgr := a.currentE2EE()
	group := isGroupMID(chatID)

	plain := a.noE2EE()
	if !plain && mgr == nil {
		return nil, errors.New("LINE encryption is not ready yet")
	}
	var peerRaw int
	var peerPub string
	if !plain {
		if group {
			plain = a.isGroupNoE2EE(chatID)
		} else {
			var err error
			peerRaw, peerPub, err = a.ensurePeerKey(ctx, mgr, chatID)
			if line.IsNoUsableE2EEPublicKey(err) {
				plain = true
			} else if err != nil {
				return nil, fmt.Errorf("failed to get peer key: %w", err)
			}
		}
	}
	if !plain && group {
		err := a.fetchGroupKey(ctx, mgr, chatID, 0)
		switch {
		case err == nil:
		case line.IsMemberSettingsOff(err) || line.IsNoUsableE2EEGroupKey(err):
			// A member has Letter Sealing off, so the group isn't encrypted.
			a.markGroupNoE2EE(chatID)
			plain = true
		case errors.Is(err, line.ErrGroupKeyNotFound):
			// The connector registers a new group key here; this helper
			// leaves that to the official apps.
			return nil, errors.New("this group has no encryption key yet; send the first message from the LINE app")
		default:
			return nil, fmt.Errorf("failed to get group key: %w", err)
		}
	}

	encrypt := func() ([]string, error) {
		if group {
			return mgr.EncryptGroupMessage(chatID, self, text)
		}
		myRaw, myKeyID, err := mgr.MyKeyIDs()
		if err != nil {
			return nil, fmt.Errorf("missing own E2EE key: %w", err)
		}
		return mgr.EncryptMessageV2(chatID, self, myKeyID, peerPub, myRaw, peerRaw, contentText, text)
	}

	now := time.Now().UnixMilli()
	msg := &line.Message{
		ID:              fmt.Sprintf("local-%d", now),
		From:            self,
		To:              chatID,
		ToType:          toTypeFor(chatID),
		CreatedTime:     json.Number(strconv.FormatInt(now, 10)),
		ContentType:     contentText,
		ContentMetadata: map[string]string{},
	}
	if plain {
		msg.Text = text
	} else {
		chunks, err := encrypt()
		if err != nil {
			return nil, fmt.Errorf("encrypt failed: %w", err)
		}
		msg.Chunks = chunks
		msg.ContentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(chunks))
	}

	send := func() (*line.Message, error) {
		seq := a.nextReqSeq(true)
		return callResult(a, ctx, func(c *line.Client) (*line.Message, error) {
			return c.SendMessage(seq, msg)
		})
	}
	sent, err := send()
	if err != nil && !group && !plain && line.IsE2EEReceiverKeyRejected(err) {
		// The peer rotated their key: renegotiate and retry once.
		a.forgetPeerKey(chatID, peerRaw)
		newRaw, newPub, errPeer := a.ensurePeerKey(ctx, mgr, chatID)
		if errPeer == nil && newRaw != peerRaw {
			peerRaw, peerPub = newRaw, newPub
			chunks, errEnc := encrypt()
			if errEnc == nil {
				msg.Chunks = chunks
				msg.ContentMetadata["e2eeVersion"] = strconv.Itoa(e2ee.ChunksVersion(chunks))
				sent, err = send()
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("send failed: %w", err)
	}

	m := Message{ID: msg.ID, ChatID: chatID, From: self, SenderName: "You", FromMe: true, Time: now, Text: text}
	if sent != nil && sent.ID != "" {
		m.ID = sent.ID
		if t, err := sent.CreatedTime.Int64(); err == nil && t > 0 {
			m.Time = t
		}
	}
	a.mu.Lock()
	if chat := a.chats[chatID]; chat != nil {
		if chat.loaded && !containsMessage(chat.messages, m.ID) {
			chat.messages = appendMessage(chat.messages, m)
		}
		chat.LastTime, chat.lastMsgID, chat.Preview = max(chat.LastTime, m.Time), m.ID, previewText(m)
	}
	a.mu.Unlock()
	a.unread.Clear(chatID)
	a.publishUnread()
	a.publishChats()
	return &m, nil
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
	}
	a.mu.Unlock()
	if a.unread.Clear(chatID) {
		a.publishUnread()
		a.publishChats()
	}
	return nil
}
