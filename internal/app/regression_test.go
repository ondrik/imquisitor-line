package app

// Regression tests for bugs found in a code review. A test that starts with
// knownBug(t, N) guards issue #N, which is still open: it is skipped unless
// IMQL_KNOWN_BUGS=1 (and then fails). Remove the knownBug line with the fix.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

// #1: a message ingested while Messages() is fetching the first page of a
// chat must be in the cache once the fetch completes.
func TestMessageDuringFirstLoadIsKept(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getRecentMessagesV2": func([]byte) any {
			close(started)
			<-release // LINE is slow (E2EE keys, contacts...)
			return []line.Message{lineText("500", "u2", "uSelf", 1000)}
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 1000}, lastMsgID: "500"}

	done := make(chan []Message)
	go func() {
		msgs, err := a.Messages(t.Context(), "u2")
		if err != nil {
			t.Error(err)
		}
		done <- msgs
	}()
	<-started
	// Bob sends 501 while the first page is loading.
	a.handleOperation(t.Context(), nil, nil, recvOp("501", "u2", 2000))
	close(release)
	<-done

	msgs, _ := a.Messages(t.Context(), "u2")
	var ids []string
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}
	a.mu.Lock()
	last := a.chats["u2"].lastMsgID
	a.mu.Unlock()
	if !containsMessage(msgs, "501") {
		t.Errorf("message 501, received during the first load, is missing from the chat cache %v (lastMsgID %s)", ids, last)
	}
}

// #2: a chat-list reload (fullSync) must not commit a snapshot of the message
// boxes taken before messages that were ingested while it ran.
func TestChatListReloadKeepsLiveMessages(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	box := line.MessageBox{ID: "u2", UnreadCount: "0", LastMessages: []line.Message{lineText("500", "u2", "uSelf", 1000)}}
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getMessageBoxes": func([]byte) any {
			return line.MessageBoxesResponse{MessageBoxes: []line.MessageBox{box}}
		},
		"getAllChatMids": func([]byte) any {
			close(started)
			<-release // contacts, groups and rooms take seconds
			return line.GetAllChatMidsResponse{}
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	delete(a.chats, "c1")
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 1000, Preview: "hi 500"}, lastMsgID: "500"}

	ctx, cancel := context.WithCancel(t.Context())
	r := &run{ctx: ctx, cancel: cancel}
	done := make(chan error)
	go func() { done <- a.loadChats(ctx, r, nil) }()
	<-started
	// During the reload: a message in an existing chat and the first message
	// from someone new (u3).
	a.handleOperation(ctx, r, nil, recvOp("501", "u2", 2000))
	a.handleOperation(ctx, r, nil, recvOp("600", "u3", 2100))
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.bg.Wait() // loadPreviews, refreshChat
	cancel()

	after := chatByID(a, "u2")
	a.mu.Lock()
	lastID := a.chats["u2"].lastMsgID
	a.mu.Unlock()
	if after.Unread != 1 {
		t.Errorf("unread count of u2 = %d, want 1 (message 501 was never read)", after.Unread)
	}
	if after.LastTime != 2000 || lastID != "501" || after.Preview != "hi 501" {
		t.Errorf("u2 went back to the snapshot: LastTime=%d lastMsgID=%s preview=%q, want 2000, 501, \"hi 501\"", after.LastTime, lastID, after.Preview)
	}
	if c := chatByID(a, "u3"); c == nil {
		t.Errorf("chat u3, created by a message during the reload, disappeared from the list")
	} else if c.Unread != 1 {
		t.Errorf("u3 unread = %d, want 1", c.Unread)
	}
}

// #2: a reload must keep the unread @mention marker of a chat that still has
// unread messages.
func TestChatListReloadKeepsMention(t *testing.T) {
	box := line.MessageBox{ID: "c1", UnreadCount: "1", LastMessages: []line.Message{lineText("101", "u2", "c1", 1000)}}
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getMessageBoxes": func([]byte) any {
			return line.MessageBoxesResponse{MessageBoxes: []line.MessageBox{box}}
		},
		"getAllChatMids": func([]byte) any { return line.GetAllChatMidsResponse{MemberChatMids: []string{"c1"}} },
		"getChats":       func([]byte) any { return line.GetChatsResponse{} },
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.chats["c1"].Mentioned, a.chats["c1"].LastTime, a.chats["c1"].lastMsgID = true, 1000, "101"
	a.unread.Reset(map[string]int{"c1": 1})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &run{ctx: ctx, cancel: cancel}
	if err := a.loadChats(ctx, r, nil); err != nil {
		t.Fatal(err)
	}
	r.bg.Wait()
	c := chatByID(a, "c1")
	if c.Unread != 1 {
		t.Fatalf("c1 unread = %d after the reload, want 1", c.Unread)
	}
	if !c.Mentioned {
		t.Errorf("unread @mention marker of c1 dropped by the reload")
	}
}

// #3: after paging back past maxCachedMessages, a new message trims the cache;
// the next "Load earlier messages" must continue where the cache now starts,
// leaving no gap.
func TestTrimmedCacheLeavesNoHistoryGap(t *testing.T) {
	// The chat's history on the server: IDs 1000..1299, time = ID.
	var history []line.Message
	for id := 1000; id < 1300; id++ {
		history = append(history, lineText(strconv.Itoa(id), "u2", "c1", int64(id)))
	}
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getRecentMessagesV2": func([]byte) any { return history[len(history)-recentMessages:] },
		"getPreviousMessagesV2WithRequest": func(body []byte) any {
			var args []json.RawMessage
			var req struct {
				EndMessageID line.MessageIDWrapper `json:"endMessageId"`
				Count        int                   `json:"messagesCount"`
			}
			_ = json.Unmarshal(body, &args)
			_ = json.Unmarshal(args[0], &req)
			end, _ := strconv.Atoi(req.EndMessageID.MessageID)
			// The page includes the cursor message itself.
			i := end - 1000 + 1
			return history[max(0, i-req.Count-1):i]
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.chats["c1"] = &chatEntry{Chat: Chat{ID: "c1", Name: "Group", Group: true}}
	ctx := t.Context()
	if _, err := a.Messages(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	for range 4 { // scroll up 4 pages: 250 messages cached
		if _, _, err := a.OlderMessages(ctx, "c1"); err != nil {
			t.Fatal(err)
		}
	}
	a.recordSent(Message{ID: "9999", ChatID: "c1", FromMe: true, Time: 5000})
	if _, _, err := a.OlderMessages(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	msgs, _ := a.Messages(ctx, "c1")
	prev := 0
	for _, m := range msgs {
		id, _ := strconv.Atoi(m.ID)
		if id == 9999 {
			continue
		}
		if prev != 0 && id != prev+1 {
			t.Errorf("history gap: message %d is followed by %d; messages %d..%d can't be loaded any more", prev, id, prev+1, id-1)
		}
		prev = id
	}
}

// #4: logging in again to the same account (after "LINE ended this session",
// which keeps the session file but drops the tokens) keeps the muted chats.
func TestReloginKeepsMutedChats(t *testing.T) {
	installFakeLINE(t, &fakeLINE{handlers: map[string]func([]byte) any{
		"getProfile": func([]byte) any { return line.Profile{Mid: "uSelf", DisplayName: "Me"} },
	}})
	a := newReactionTestApp(t)
	a.mu.Lock()
	a.sess = &store.Session{Mid: "uSelf", AccessToken: "old", NoE2EE: true, MutedChats: []string{"c1"}}
	a.mu.Unlock()
	a.sessionEnded(errors.New("V3_TOKEN_CLIENT_LOGGED_OUT"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.mu.Lock()
	a.login = &loginProc{ctx: ctx, cancel: cancel}
	a.mu.Unlock()
	if err := a.finishLogin(ctx, &line.LoginResult{AuthToken: "tok", NoE2EE: true}); err != nil {
		t.Fatal(err)
	}
	a.stopRun(true)
	a.mu.Lock()
	muted := a.sess.MutedChats
	a.mu.Unlock()
	if len(muted) != 1 || muted[0] != "c1" {
		t.Errorf("muted chats after logging in again = %v, want [c1]", muted)
	}
}

// #5: registering media refs past maxMediaRefs must not drop the most recent
// ones, whose messages are on screen.
func TestMediaRefsKeepRecentAfterLimit(t *testing.T) {
	a := newReactionTestApp(t)
	sticker := func(id string) *line.Message {
		return &line.Message{ID: id, ContentType: contentSticker, ContentMetadata: map[string]string{"STKID": "123"}}
	}
	for i := range maxMediaRefs - 1 {
		a.mediaInfoFor(sticker(strconv.Itoa(i)), "")
	}
	// The newest message of an open chat, its picture already downloaded.
	if a.mediaInfoFor(sticker("shown"), "") == nil {
		t.Fatal("no media info")
	}
	a.media.store("shown", cachedMedia{data: []byte("png"), mime: "image/png"})
	if _, _, err := a.Media(t.Context(), "shown", false); err != nil {
		t.Fatal(err)
	}
	// One more sticker anywhere (another chat's preview, a live message).
	a.mediaInfoFor(sticker("next"), "")
	if _, _, err := a.Media(t.Context(), "shown", false); err != nil {
		t.Errorf("/api/media/shown after one more media message: %v (the ref registered one step earlier was dropped)", err)
	}
}

// #7: resuming a saved revision replays "msg A, read on the phone, msg B" on
// top of counts loaded from the message boxes (B unread); B stays unread.
func TestReplayedReadKeepsLaterUnread(t *testing.T) {
	a := newLoggedInApp(t)
	// What loadChats builds from the boxes: last message 201 @2000, 1 unread.
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 2000}, lastMsgID: "201"}
	a.unread.Reset(map[string]int{"u2": 1})
	ctx := t.Context()
	// Replay from the saved revision.
	a.handleOperation(ctx, nil, nil, recvOp("200", "u2", 1000))
	a.handleOperation(ctx, nil, nil, line.Operation{Type: opSendChatChecked, Param1: "u2", Param2: "200", CreatedTime: "1500"})
	a.handleOperation(ctx, nil, nil, recvOp("201", "u2", 2000))
	if got := a.unread.Get("u2"); got != 1 {
		t.Errorf("unread after replay = %d, want 1 (201 was sent after the read)", got)
	}
}

// Control for #7: a live read of the newest message clears the count.
func TestLiveReadClearsUnread(t *testing.T) {
	a := newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}}
	ctx := t.Context()
	a.handleOperation(ctx, nil, nil, recvOp("300", "u2", 3000))
	a.handleOperation(ctx, nil, nil, recvOp("301", "u2", 3100))
	a.handleOperation(ctx, nil, nil, line.Operation{Type: opSendChatChecked, Param1: "u2", Param2: "301", CreatedTime: "3200"})
	if got := a.unread.Get("u2"); got != 0 {
		t.Errorf("unread after reading the newest message = %d, want 0", got)
	}
}

// #8: an unsent last message leaves the chat-list preview and the unread
// count.
func TestUnsendUpdatesPreviewAndUnread(t *testing.T) {
	a := newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}}
	ctx := t.Context()
	a.handleOperation(ctx, nil, nil, recvOp("300", "u2", 3000))
	a.handleOperation(ctx, nil, nil, recvOp("301", "u2", 3100))
	a.handleOperation(ctx, nil, nil, line.Operation{Type: opUnsendRemote, Param1: "u2", Param2: "301"})
	c := chatByID(a, "u2")
	if c.Preview == "hi 301" {
		t.Errorf("unsent message still shown as the chat preview")
	}
	if c.Unread != 1 {
		t.Errorf("unread = %d, want 1 (only 300 is left)", c.Unread)
	}
}

// #8: the media of an unsent message is no longer served.
func TestUnsendDropsMedia(t *testing.T) {
	a := newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}}
	stk := line.Message{ID: "302", From: "u2", To: "uSelf", ContentType: contentSticker, CreatedTime: "3000",
		ContentMetadata: map[string]string{"STKID": "123"}}
	a.handleOperation(t.Context(), nil, nil, line.Operation{Type: opReceiveMessage, Message: &stk})
	a.media.store("302", cachedMedia{data: []byte("png"), mime: "image/png"})
	a.handleOperation(t.Context(), nil, nil, line.Operation{Type: opUnsendRemote, Param1: "u2", Param2: "302"})
	if _, _, err := a.Media(t.Context(), "302", false); err == nil {
		t.Errorf("media of an unsent message is still served")
	}
}

// #9: op 126 (invitation cancelled, Param3 = invitee) removes our invite card.
func TestCancelledInvitationRemovesInvite(t *testing.T) {
	a := newLoggedInApp(t)
	a.chats["c9"] = &chatEntry{Chat: Chat{ID: "c9", Name: "Party", Group: true, Invited: true}}
	a.handleOperation(t.Context(), nil, nil, line.Operation{Type: 126, Param1: "c9", Param2: "u2", Param3: "uSelf"})
	if chatByID(a, "c9") != nil {
		t.Errorf("invite card for c9 stays after the invitation was cancelled")
	}
}

// Control for #9: someone else's cancelled invitation keeps the group.
func TestCancelledInvitationOfOtherKeepsGroup(t *testing.T) {
	a := newLoggedInApp(t)
	a.handleOperation(t.Context(), nil, nil, line.Operation{Type: 126, Param1: "c1", Param2: "u2", Param3: "u7"})
	if chatByID(a, "c1") == nil {
		t.Errorf("a group was dropped because someone else's invitation was cancelled")
	}
}

// #9: op 127 (left the group on another device) removes the group and its
// unread count.
func TestGroupLeftOnOtherDeviceIsRemoved(t *testing.T) {
	a := newLoggedInApp(t)
	a.unread.Reset(map[string]int{"c1": 3})
	a.handleOperation(t.Context(), nil, nil, line.Operation{Type: 127, Param1: "c1"})
	if chatByID(a, "c1") != nil || a.unread.Total() != 0 {
		t.Errorf("group left on the phone stays in the list (unread total %d)", a.unread.Total())
	}
}

// #10: a failed GetPageInfo (here a 503) is not cached as "no preview".
func TestPreviewRetriedAfterFailure(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	f := &fakeLINE{raw: map[string]func(*http.Request) *http.Response{
		"get": func(r *http.Request) *http.Response {
			if fail.Load() {
				return jsonResp(r, 503, `{}`)
			}
			return jsonResp(r, 200, `{"code":0,"result":{"title":"Example","summary":"x","domain":"example.com"}}`)
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	const u = "https://example.com/"
	if p, err := a.Preview(t.Context(), u); p != nil {
		t.Fatalf("first call: %+v %v", p, err)
	}
	fail.Store(false) // LINE is back
	if p, err := a.Preview(t.Context(), u); p == nil {
		t.Errorf("link preview stays empty after a transient failure (err %v)", err)
	}
}

// #10: errNotLoggedIn while the token is missing (reconnecting) is not cached
// either.
func TestPreviewRetriedAfterNotLoggedIn(t *testing.T) {
	f := &fakeLINE{raw: map[string]func(*http.Request) *http.Response{
		"get": func(r *http.Request) *http.Response {
			return jsonResp(r, 200, `{"code":0,"result":{"title":"Example","summary":"x","domain":"example.com"}}`)
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.mu.Lock()
	a.sess.AccessToken = ""
	a.mu.Unlock()
	const u = "https://example.com/"
	_, _ = a.Preview(t.Context(), u)
	a.mu.Lock()
	a.sess.AccessToken = "tok"
	a.mu.Unlock()
	if p, _ := a.Preview(t.Context(), u); p == nil {
		t.Errorf("link preview stays empty after the token came back")
	}
}

// #53: resuming a saved revision replays "I replied on the phone (t=1000),
// then Bob wrote (t=2000)" on top of the counts loaded from the message boxes
// (1 unread). Bob's message must stay unread.
func TestReplayedOwnMessageKeepsLaterUnread(t *testing.T) {
	a := newLoggedInApp(t)
	// What loadChats builds from the boxes: last message 201 @2000, 1 unread.
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 2000}, lastMsgID: "201"}
	a.unread.Reset(map[string]int{"u2": 1})
	ctx := t.Context()
	// Replay from the saved revision.
	own := lineText("200", "uSelf", "u2", 1000)
	a.handleOperation(ctx, nil, nil, line.Operation{Type: opSendMessage, Message: &own})
	a.handleOperation(ctx, nil, nil, recvOp("201", "u2", 2000))
	if got := a.unread.Get("u2"); got != 1 {
		t.Errorf("unread after replay = %d, want 1 (201 came after my message)", got)
	}
}

// #57: a reply from Bob is ingested while our own Send is still in flight
// (after LINE has created our message, before Send returns). The chat must
// keep pointing at Bob's newer reply, and MarkRead must mark it read.
func TestSendDoesNotHideNewerReply(t *testing.T) {
	var a *App
	var checked string
	installFakeLINE(t, &fakeLINE{
		handlers: map[string]func([]byte) any{
			"sendChatChecked": func(b []byte) any { checked = string(b); return nil },
		},
		raw: map[string]func(r *http.Request) *http.Response{
			"sendMessage": func(r *http.Request) *http.Response {
				// Bob's reply (created 1 ms after ours) arrives on the stream.
				a.handleOperation(context.Background(), nil, nil, recvOp("301", "u2", 3001))
				return jsonResp(r, 200, `{"code":0,"data":{"id":"300","createdTime":3000}}`)
			},
		},
	})
	a = newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}, loaded: true}
	ctx := t.Context()

	if _, err := a.Send(ctx, "u2", "hello", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	c := chatByID(a, "u2")
	if err := a.MarkRead(ctx, "u2"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	last := a.chats["u2"].lastMsgID
	a.mu.Unlock()
	if c.Preview != "hi 301" {
		t.Errorf("preview = %q, want Bob's newer reply %q", c.Preview, "hi 301")
	}
	if last != "301" {
		t.Errorf("lastMsgID = %s, want 301", last)
	}
	if !strings.Contains(checked, `"301"`) {
		t.Errorf("sendChatChecked = %s, want it to mark 301 read", checked)
	}
}

// #54: a chat read on another device while the chat list is reloading must
// stay read.
func TestReadDuringChatListReloadIsKept(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	box := line.MessageBox{ID: "u2", UnreadCount: "2", LastMessages: []line.Message{lineText("501", "u2", "uSelf", 2000)}}
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getMessageBoxes": func([]byte) any {
			return line.MessageBoxesResponse{MessageBoxes: []line.MessageBox{box}}
		},
		"getAllChatMids": func([]byte) any {
			close(started)
			<-release // contacts, groups and rooms take seconds
			return line.GetAllChatMidsResponse{}
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	delete(a.chats, "c1")
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 2000}, lastMsgID: "501"}
	a.unread.Reset(map[string]int{"u2": 2})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &run{ctx: ctx, cancel: cancel}
	done := make(chan error)
	go func() { done <- a.loadChats(ctx, r, nil) }()
	<-started // the message-box snapshot (unread=2) has been taken
	// The user reads the chat on the phone.
	a.handleOperation(ctx, r, nil, line.Operation{Type: opSendChatChecked, Param1: "u2", Param2: "501"})
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.bg.Wait()
	if n := chatByID(a, "u2").Unread; n != 0 {
		t.Errorf("after the reload: unread=%d, want 0 (read on the phone during the reload)", n)
	}
}

// #54: the same for a chat read here (MarkRead) during the reload; a message
// that arrives after the read still counts.
func TestMarkReadDuringChatListReloadIsKept(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	box := line.MessageBox{ID: "u2", UnreadCount: "2", LastMessages: []line.Message{lineText("501", "u2", "uSelf", 2000)}}
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getMessageBoxes": func([]byte) any {
			return line.MessageBoxesResponse{MessageBoxes: []line.MessageBox{box}}
		},
		"getAllChatMids": func([]byte) any {
			close(started)
			<-release
			return line.GetAllChatMidsResponse{}
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	delete(a.chats, "c1")
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 2000}, lastMsgID: "501"}
	a.unread.Reset(map[string]int{"u2": 2})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &run{ctx: ctx, cancel: cancel}
	done := make(chan error)
	go func() { done <- a.loadChats(ctx, r, nil) }()
	<-started
	if err := a.MarkRead(ctx, "u2"); err != nil {
		t.Fatal(err)
	}
	a.handleOperation(ctx, r, nil, recvOp("502", "u2", 3000))
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.bg.Wait()
	if n := chatByID(a, "u2").Unread; n != 1 {
		t.Errorf("after the reload: unread=%d, want 1 (read here during the reload, then 502 arrived)", n)
	}
}

// #55: LINE ends the session while the chat list is loading
// (getMessageBoxes succeeds with one chat and 3 unread, then getAllChatMids
// answers "logged out"); the chat list and unread count must stay empty.
func TestSessionEndedDuringChatLoad(t *testing.T) {
	box := line.MessageBox{ID: "u2", UnreadCount: "3",
		LastMessages: []line.Message{lineText("500", "u2", "uSelf", 1000)}}
	f := &fakeLINE{
		handlers: map[string]func([]byte) any{
			"getMessageBoxes": func([]byte) any {
				return line.MessageBoxesResponse{MessageBoxes: []line.MessageBox{box}}
			},
		},
		raw: map[string]func(*http.Request) *http.Response{
			"getAllChatMids": func(r *http.Request) *http.Response {
				return jsonResp(r, 401, `{"code":10004,"message":"REQUEST_NEED_LOGIN"}`)
			},
		},
	}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	delete(a.chats, "c1")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &run{ctx: ctx, cancel: cancel}
	a.mu.Lock()
	a.run = r
	a.mu.Unlock()

	_ = a.loadChats(ctx, r, nil)
	r.bg.Wait()

	st := a.Status()
	if st.LoggedIn {
		t.Fatal("session should have ended")
	}
	if n := len(a.Chats()); n != 0 || st.Unread != 0 {
		t.Errorf("after LINE ended the session: %d chats, unread=%d, title=%q; want 0 chats, unread=0, title \"LINE\"",
			n, st.Unread, st.Title)
	}
}

// #55: a refresh of a chat that finishes after its run was cancelled (e.g.
// LINE ended the session) doesn't write into the chat list.
func TestRefreshChatAfterRunCancelledWritesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	installFakeLINE(t, &fakeLINE{handlers: map[string]func([]byte) any{
		"getChats": func([]byte) any {
			cancel() // the session ends while the request is in flight
			return line.GetChatsResponse{Chats: []line.Chat{{ChatMid: "c1", ChatName: "Old session"}}}
		},
	}})
	a := newLoggedInApp(t)
	a.mu.Lock()
	a.chats["c1"].Name = "Family"
	a.mu.Unlock()
	a.refreshChat(ctx, "c1")
	if c := chatByID(a, "c1"); c.Name != "Family" {
		t.Errorf("refresh from a cancelled run renamed the chat to %q", c.Name)
	}
}

// #46: a transient error while refreshing a group must not rename it to
// "Group", drop its avatar or unmute it.
func TestRefreshChatFailureKeepsGroupInfo(t *testing.T) {
	installFakeLINE(t, &fakeLINE{raw: map[string]func(*http.Request) *http.Response{
		"getChats": func(r *http.Request) *http.Response {
			return jsonResp(r, 503, `{"code":1,"message":"unavailable"}`)
		},
	}})
	a := newLoggedInApp(t)
	a.mu.Lock()
	a.chats["c1"].Name, a.chats["c1"].picture, a.chats["c1"].MutedInLINE = "Family", "/0hAbc", true
	a.mu.Unlock()

	a.refreshChat(t.Context(), "c1")

	c := chatByID(a, "c1")
	if c.Name != "Family" || !c.HasAvatar || !c.Muted {
		t.Errorf("failed refresh overwrote the group: name=%q has_avatar=%v muted=%v, want %q, true, true", c.Name, c.HasAvatar, c.Muted, "Family")
	}
}

// #46: the same for a 1:1 chat whose contact can't be fetched.
func TestRefreshChatFailureKeepsContact(t *testing.T) {
	installFakeLINE(t, &fakeLINE{raw: map[string]func(*http.Request) *http.Response{
		"getContactsV2": func(r *http.Request) *http.Response {
			return jsonResp(r, 503, `{"code":1,"message":"unavailable"}`)
		},
	}})
	a := newLoggedInApp(t)
	a.mu.Lock()
	a.contacts["u2"] = contact{name: "Bob", picture: "/0hBob"}
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}, picture: "/0hBob"}
	a.mu.Unlock()

	a.refreshChat(t.Context(), "u2")

	c := chatByID(a, "u2")
	if c.Name != "Bob" || !c.HasAvatar || a.contactName("u2") != "Bob" {
		t.Errorf("failed refresh overwrote the contact: chat name=%q has_avatar=%v contact=%q, want Bob", c.Name, c.HasAvatar, a.contactName("u2"))
	}
}

// #46: a chat-list reload whose group batch fails keeps the groups' names,
// avatars and LINE mute state.
func TestChatListReloadFailureKeepsGroupInfo(t *testing.T) {
	f := &fakeLINE{
		handlers: map[string]func([]byte) any{
			"getAllChatMids": func([]byte) any { return line.GetAllChatMidsResponse{MemberChatMids: []string{"c1", "c2"}} },
		},
		raw: map[string]func(*http.Request) *http.Response{
			"getChats": func(r *http.Request) *http.Response {
				return jsonResp(r, 503, `{"code":1,"message":"unavailable"}`)
			},
		},
	}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.mu.Lock()
	a.chats["c1"].Name, a.chats["c1"].picture, a.chats["c1"].MutedInLINE = "Family", "/0hAbc", true
	a.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &run{ctx: ctx, cancel: cancel}
	if err := a.loadChats(ctx, r, nil); err != nil {
		t.Fatal(err)
	}
	r.bg.Wait()
	if c := chatByID(a, "c1"); c.Name != "Family" || !c.HasAvatar || !c.Muted {
		t.Errorf("failed reload overwrote the group: name=%q has_avatar=%v muted=%v, want %q, true, true", c.Name, c.HasAvatar, c.Muted, "Family")
	}
	if c := chatByID(a, "c2"); c == nil || c.Name != "Group" {
		t.Errorf("a new group whose info couldn't be fetched: %+v, want the name \"Group\"", c)
	}
}

// msgRange is lineText messages 1000+lo .. 1000+hi from u2, one second apart.
func msgRange(lo, hi int) []line.Message {
	var out []line.Message
	for i := lo; i <= hi; i++ {
		out = append(out, lineText(strconv.Itoa(1000+i), "u2", "uSelf", int64(i*1000)))
	}
	return out
}

// #44: 300 messages arrive while chat u2 is not open; then it is opened and
// "Load earlier messages" is used once. The first page must be the newest
// messages without a gap, and the history must stay in time order.
func TestPendingOverflowLeavesGap(t *testing.T) {
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getRecentMessagesV2":              func([]byte) any { return msgRange(251, 300) },
		"getPreviousMessagesV2WithRequest": func([]byte) any { return msgRange(201, 251) }, // includes cursor 1251
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}}
	for i := 1; i <= 300; i++ {
		a.handleOperation(t.Context(), nil, nil, recvOp(strconv.Itoa(1000+i), "u2", int64(i*1000)))
	}
	msgs, err := a.Messages(t.Context(), "u2")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 || msgs[len(msgs)-1].ID != "1300" {
		t.Fatalf("first page doesn't end with the newest message 1300: %d messages", len(msgs))
	}
	for i := 1; i < len(msgs); i++ {
		p, _ := strconv.Atoi(msgs[i-1].ID)
		c, _ := strconv.Atoi(msgs[i].ID)
		if c != p+1 {
			t.Errorf("first page: messages %d..%d are missing (shown: %s then %s)", p+1, c-1, msgs[i-1].ID, msgs[i].ID)
		}
	}
	if _, _, err := a.OlderMessages(t.Context(), "u2"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	all := slices.Clone(a.chats["u2"].messages)
	a.mu.Unlock()
	for i := 1; i < len(all); i++ {
		if all[i].Time < all[i-1].Time {
			t.Errorf("after Load earlier: %s is placed before %s, out of time order", all[i-1].ID, all[i].ID)
			break
		}
	}
}

// olderPages answers getPreviousMessagesV2WithRequest from history, whose
// message IDs are first, first+1, ...: the count messages before the cursor,
// and the cursor itself, as LINE does.
func olderPages(history []line.Message, first int) func([]byte) any {
	return func(body []byte) any {
		var args []json.RawMessage
		var req struct {
			EndMessageID line.MessageIDWrapper `json:"endMessageId"`
			Count        int                   `json:"messagesCount"`
		}
		_ = json.Unmarshal(body, &args)
		_ = json.Unmarshal(args[0], &req)
		end, _ := strconv.Atoi(req.EndMessageID.MessageID)
		i := end - first + 1
		return history[max(0, i-req.Count-1):i]
	}
}

// #45: a chat that is not open gets 120 live messages; opening it and
// scrolling up must still reach the 900 messages of older history.
func TestOlderAfterManyPendingMessages(t *testing.T) {
	// Server history: IDs 100..1119, time = ID. 1000..1119 arrive live.
	var history []line.Message
	for id := 100; id < 1120; id++ {
		history = append(history, lineText(strconv.Itoa(id), "u2", "uSelf", int64(id)))
	}
	installFakeLINE(t, &fakeLINE{handlers: map[string]func([]byte) any{
		"getRecentMessagesV2":              func([]byte) any { return history[len(history)-recentMessages:] },
		"getPreviousMessagesV2WithRequest": olderPages(history, 100),
	}})
	a := newLoggedInApp(t)
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob", LastTime: 999}, lastMsgID: "999"}
	for id := 1000; id < 1120; id++ { // chat not open: these go to pending
		a.handleOperation(t.Context(), nil, nil, recvOp(strconv.Itoa(id), "u2", int64(id)))
	}
	if _, err := a.Messages(t.Context(), "u2"); err != nil {
		t.Fatal(err)
	}
	older, hasMore, err := a.OlderMessages(t.Context(), "u2")
	if err != nil {
		t.Fatal(err)
	}
	if len(older) == 0 || !hasMore || older[len(older)-1].ID != "999" {
		t.Errorf("Load earlier returned %d messages, hasMore=%v; want the ones up to 999 and more to come", len(older), hasMore)
	}
}

// #45: a page of already cached messages (here: the cursor is behind cached
// messages) isn't the start of the chat; paging goes on behind it.
func TestOlderSkipsAlreadyCachedPage(t *testing.T) {
	var history []line.Message
	for id := 100; id < 300; id++ {
		history = append(history, lineText(strconv.Itoa(id), "u2", "uSelf", int64(id)))
	}
	installFakeLINE(t, &fakeLINE{handlers: map[string]func([]byte) any{
		"getPreviousMessagesV2WithRequest": olderPages(history, 100),
	}})
	a := newLoggedInApp(t)
	var cached []Message
	for id := 200; id < 300; id++ {
		cached = append(cached, Message{ID: strconv.Itoa(id), ChatID: "u2", From: "u2", Time: int64(id)})
	}
	a.chats["u2"] = &chatEntry{Chat: Chat{ID: "u2", Name: "Bob"}, loaded: true, messages: cached,
		older: &line.MessageIDWrapper{MessageID: "260", DeliveredTime: "260"}}
	older, hasMore, err := a.OlderMessages(t.Context(), "u2")
	if err != nil {
		t.Fatal(err)
	}
	if len(older) == 0 || !hasMore || older[len(older)-1].ID != "199" {
		t.Errorf("Load earlier returned %d messages, hasMore=%v; want the ones up to 199 and more to come", len(older), hasMore)
	}
}

// #56: two overlapping "Load earlier messages" requests for one chat must
// not put the same page into the cache twice.
func TestConcurrentOlderMessagesNoDuplicates(t *testing.T) {
	var history []line.Message
	for id := 1000; id < 1300; id++ {
		history = append(history, lineText(strconv.Itoa(id), "u2", "c1", int64(id)))
	}
	var arrived sync.WaitGroup
	arrived.Add(2)
	release := make(chan struct{})
	var calls atomic.Int32
	pages := olderPages(history, 1000)
	f := &fakeLINE{handlers: map[string]func([]byte) any{
		"getRecentMessagesV2": func([]byte) any { return history[len(history)-recentMessages:] },
		"getPreviousMessagesV2WithRequest": func(body []byte) any {
			if calls.Add(1) <= 2 {
				arrived.Done()
				<-release // hold both requests until both have been sent
			}
			return pages(body)
		},
	}}
	installFakeLINE(t, f)
	a := newLoggedInApp(t)
	a.chats["c1"] = &chatEntry{Chat: Chat{ID: "c1", Name: "Group", Group: true}}
	ctx := t.Context()
	if _, err := a.Messages(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := a.OlderMessages(ctx, "c1"); err != nil {
				t.Error(err)
			}
		}()
	}
	arrived.Wait()
	close(release)
	wg.Wait()

	msgs, _ := a.Messages(ctx, "c1") // served from the cache
	count := map[string]int{}
	dups := 0
	for _, m := range msgs {
		count[m.ID]++
		if count[m.ID] == 2 {
			dups++
		}
	}
	if dups > 0 || len(msgs) != 100 {
		t.Errorf("cached %d messages (want 100), %d IDs appear more than once", len(msgs), dups)
	}
	// The next page continues behind the cached ones.
	older, _, err := a.OlderMessages(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(older) == 0 || older[len(older)-1].ID != "1199" {
		t.Errorf("next Load earlier returned %d messages, want the ones up to 1199", len(older))
	}
}
