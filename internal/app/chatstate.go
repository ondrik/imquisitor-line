package app

import (
	"context"
	"errors"
	"slices"

	"github.com/beeper/line/pkg/line"
)

// Operations for group invitations, as in the connector's consts.go.
const (
	opInviteIntoChat         = 123
	opNotifiedInviteIntoChat = 124
	opAcceptChatInvitation   = 129
	opRejectChatInvitation   = 131
	opCancelInvitation       = 126 // Param3: the invitee whose invitation was cancelled
	opDeleteSelfFromChat     = 127 // the user left the group on another device
	opReadReceipt            = 55
)

// mutedLocally reports whether the chat is muted in this helper.
func (a *App) mutedLocally(chatID string) bool {
	return a.sess != nil && slices.Contains(a.sess.MutedChats, chatID)
}

// mutedLocallyLocked is mutedLocally for callers holding a.mu.
func (a *App) mutedLocallyLocked(chatID string) bool { return a.mutedLocally(chatID) }

// SetMuted mutes or unmutes notifications of a chat in this helper.
func (a *App) SetMuted(chatID string, muted bool) error {
	a.mu.Lock()
	if a.chats[chatID] == nil {
		a.mu.Unlock()
		return errUnknownChat
	}
	if a.sess == nil {
		a.mu.Unlock()
		return errNotLoggedIn
	}
	list := slices.DeleteFunc(slices.Clone(a.sess.MutedChats), func(id string) bool { return id == chatID })
	if muted {
		list = append(list, chatID)
	}
	a.sess.MutedChats = list
	a.saveLocked()
	a.mu.Unlock()
	a.publishChats()
	return nil
}

// handleInviteOp handles an invitation into a group. LINE's op parameters
// don't reliably say who was invited, so like the connector's handleInvite
// the user counts as invited when they aren't a member of the group.
func (a *App) handleInviteOp(r *run, op line.Operation) {
	chatID, inviter := op.Param1, op.Param2
	if !isGroupMID(chatID) {
		return
	}
	r.bg.Go(func() {
		ctx := r.ctx
		self := a.selfMid()
		res, err := callResult(a, ctx, func(c *line.Client) (*line.GetChatsResponse, error) {
			return c.GetChats([]string{chatID}, true, true)
		})
		if err != nil || len(res.Chats) == 0 || res.Chats[0].Extra.GroupExtra == nil || self == "" {
			return
		}
		if _, member := res.Chats[0].Extra.GroupExtra.MemberMids[self]; member {
			return
		}
		name := res.Chats[0].ChatName
		if name == "" {
			name = "a group"
		}
		text := "You were invited to " + name
		if isUserMID(inviter) && inviter != self {
			a.ensureContacts(ctx, []string{inviter})
			text = a.contactName(inviter) + " invited you to " + name
		} else {
			inviter = ""
		}
		a.mu.Lock()
		chat := a.chats[chatID]
		if chat != nil && !chat.Invited {
			a.mu.Unlock()
			return
		}
		if chat == nil {
			chat = &chatEntry{Chat: Chat{ID: chatID, Group: true}}
			a.chats[chatID] = chat
		}
		chat.Name, chat.picture = name, res.Chats[0].PicturePath
		chat.Invited, chat.InvitedBy = true, inviter
		chat.LastTime = max(chat.LastTime, opTime(op))
		a.mu.Unlock()
		a.publishChats()
		a.hub.Publish(Event{Type: EventInvite, Chat: chatID, ChatName: name, Group: true, Notify: true, Text: text})
	})
}

// AcceptInvite joins a group the user was invited to.
func (a *App) AcceptInvite(ctx context.Context, chatID string) error {
	if err := a.checkInvited(chatID); err != nil {
		return err
	}
	seq := a.nextReqSeq(false)
	if err := a.call(ctx, func(c *line.Client) error { return c.AcceptChatInvitation(seq, chatID) }); err != nil {
		return err
	}
	a.joinedChat(chatID)
	go a.refreshChat(context.WithoutCancel(ctx), chatID)
	return nil
}

// DeclineInvite rejects an invitation into a group.
func (a *App) DeclineInvite(ctx context.Context, chatID string) error {
	if err := a.checkInvited(chatID); err != nil {
		return err
	}
	seq := a.nextReqSeq(false)
	if err := a.call(ctx, func(c *line.Client) error { return c.RejectChatInvitationContext(ctx, seq, chatID) }); err != nil {
		return err
	}
	a.dropChat(chatID)
	return nil
}

func (a *App) checkInvited(chatID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	chat := a.chats[chatID]
	switch {
	case chat == nil:
		return errUnknownChat
	case !chat.Invited:
		return errors.New("there is no invitation to this group")
	}
	return nil
}

// joinedChat marks an invitation as accepted (here or on another device).
func (a *App) joinedChat(chatID string) {
	a.mu.Lock()
	if chat := a.chats[chatID]; chat != nil {
		chat.Invited, chat.InvitedBy = false, ""
	}
	a.mu.Unlock()
	a.publishChats()
}

// dropChat removes a chat from the list (a declined invitation).
func (a *App) dropChat(chatID string) {
	a.mu.Lock()
	delete(a.chats, chatID)
	a.mu.Unlock()
	if a.unread.Clear(chatID) {
		a.publishUnread()
	}
	a.publishChats()
}

// handleReadOp records that someone read a chat up to now (op 55: chat,
// reader, last message read). Messages sent before the read are read.
func (a *App) handleReadOp(op line.Operation) {
	chatID, reader := op.Param1, op.Param2
	self := a.selfMid()
	if reader == "" || reader == self {
		return
	}
	if chatID == self {
		// 1:1 chats may name the reader's side.
		chatID = reader
	}
	at := opTime(op)
	a.mu.Lock()
	chat := a.chats[chatID]
	if chat == nil {
		a.mu.Unlock()
		return
	}
	// The read covers the message LINE names, if we know it.
	if i := slices.IndexFunc(chat.messages, func(m Message) bool { return m.ID == op.Param3 }); i >= 0 && chat.messages[i].Time > at {
		at = chat.messages[i].Time
	}
	if at <= chat.ReadUntil[reader] {
		a.mu.Unlock()
		return
	}
	reads := make(map[string]int64, len(chat.ReadUntil)+1)
	for k, v := range chat.ReadUntil {
		reads[k] = v
	}
	reads[reader] = at
	chat.ReadUntil = reads
	a.mu.Unlock()
	a.hub.Publish(Event{Type: EventRead, Chat: chatID, Reads: reads})
}

// Reads returns who read the chat until when (see handleReadOp).
func (a *App) Reads(chatID string) map[string]int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if chat := a.chats[chatID]; chat != nil {
		return chat.ReadUntil
	}
	return nil
}

func opTime(op line.Operation) int64 {
	if t, err := op.CreatedTime.Int64(); err == nil && t > 0 {
		return t
	}
	return 0
}
