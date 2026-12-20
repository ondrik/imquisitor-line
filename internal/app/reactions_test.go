package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

func newReactionTestApp(t *testing.T) *App {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(st, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.contacts["u2"] = contact{name: "Bob"}
	a.chats["c1"] = &chatEntry{Chat: Chat{ID: "c1", Name: "Group", Group: true}, loaded: true,
		messages: []Message{{ID: "100", ChatID: "c1", FromMe: true, Text: "hello"}, {ID: "101", ChatID: "c1", From: "u2"}}}
	return a
}

func reactionOp(typ int, msgID, sender, param2 string) line.Operation {
	return line.Operation{Type: typ, Param1: msgID, Param2: param2, Param3: sender}
}

func TestReactionOps(t *testing.T) {
	a := newReactionTestApp(t)
	events, stop := a.Subscribe()
	defer stop()

	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "100", "u2", `{"chatMid":"c1","curr":{"predefinedReactionType":"3"}}`))
	evt := next(t, events)
	if evt.Type != EventReaction || evt.ID != "100" || len(evt.Reactions) != 1 || evt.Reactions[0].Type != 3 || evt.Reactions[0].Name != "Bob" {
		t.Fatalf("love reaction event = %+v", evt)
	}
	if !evt.Notify || evt.Text != "Bob reacted ❤️ to: hello" {
		t.Errorf("reaction to own message should notify: %+v", evt)
	}

	// Changing it replaces Bob's reaction; LINE emoji reactions keep their IDs.
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "100", "u2",
		`{"chatMid":"c1","curr":{"paidReactionType":{"productId":"670e0cce840a8236ddd4ee4c","emojiId":"079","version":"1"}}}`))
	evt = next(t, events)
	if len(evt.Reactions) != 1 || evt.Reactions[0].Product != "670e0cce840a8236ddd4ee4c" || evt.Reactions[0].Emoji != "079" {
		t.Fatalf("emoji reaction event = %+v", evt)
	}

	// Removal (no "curr").
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "100", "u2", `{"chatMid":"c1"}`))
	if evt = next(t, events); len(evt.Reactions) != 0 || evt.Notify {
		t.Fatalf("removal event = %+v", evt)
	}
	msgs, _ := a.Messages(t.Context(), "c1")
	if msgs[0].Reactions != nil {
		t.Errorf("reactions after removal = %v", msgs[0].Reactions)
	}

	// Reactions to others' messages aren't notified; a group reaction
	// without a sender is ignored; unknown messages are ignored.
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "101", "u2", `{"chatMid":"c1","curr":{"predefinedReactionType":2}}`))
	if evt = next(t, events); evt.Notify {
		t.Errorf("reaction to someone else's message notified: %+v", evt)
	}
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "100", "", `{"chatMid":"c1","curr":{"predefinedReactionType":2}}`))
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "999", "u2", `{"chatMid":"c1","curr":{"predefinedReactionType":2}}`))
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "100", "u2", `{"chatMid":"c1","curr":{"predefinedReactionType":99}}`))
	select {
	case evt := <-events:
		t.Errorf("unexpected event %+v", evt)
	case <-time.After(50 * time.Millisecond):
	}
}

func next(t *testing.T, events <-chan Event) Event {
	t.Helper()
	select {
	case evt := <-events:
		return evt
	case <-time.After(time.Second):
		t.Fatal("no event")
		return Event{}
	}
}

func TestConvertReactions(t *testing.T) {
	a := newReactionTestApp(t)
	var list []line.MessageReaction
	if err := json.Unmarshal([]byte(`[
		{"fromUserMid":"u2","atMillis":"1","reactionType":{"predefinedReactionType":4}},
		{"fromUserMid":"u2","atMillis":"2","reactionType":{"predefinedReactionType":6}},
		{"fromUserMid":"u1","atMillis":"3","reactionType":{"paidReactionType":{"productId":"p1","emojiId":"001"}}},
		{"fromUserMid":"c9","atMillis":"4","reactionType":{"predefinedReactionType":2}},
		{"fromUserMid":"u3","atMillis":"5","reactionType":{"paidReactionType":{"productId":"../x","emojiId":"1"}}}
	]`), &list); err != nil {
		t.Fatal(err)
	}
	got := a.convertReactions(list, "u1")
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0] != (Reaction{From: "u2", Name: "Bob", Type: 6}) {
		t.Errorf("Bob's last reaction = %+v", got[0])
	}
	if got[1] != (Reaction{From: "u1", Name: "You", Me: true, Product: "p1", Emoji: "001"}) {
		t.Errorf("own reaction = %+v", got[1])
	}
}

func TestReactionChoiceValidate(t *testing.T) {
	for _, c := range []ReactionChoice{{}, {Type: 2}, {Type: 7}, {Product: "abc", Emoji: "001"}} {
		if err := c.validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for _, c := range []ReactionChoice{{Type: 1}, {Type: 8}, {Type: 2, Emoji: "1"}, {Product: "a/b", Emoji: "1"}, {Product: "a"}} {
		if c.validate() == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if opts := ReactionOptions(); len(opts) < 100 || opts[0].Type != 2 || opts[6].Product == "" {
		t.Errorf("reaction options: %d", len(opts))
	}
}

func TestPackFromProduct(t *testing.T) {
	var p line.ShopProduct
	if err := json.Unmarshal([]byte(`{"id":"11537","name":"Brown","latestVersion":"3","validUntil":"-1",
		"productTypeSummary":{"stickerSummary":{"stickerResourceType":2,"stickerHash":"h1",
		"stickerIdRanges":[{"start":"52002734","size":3},{"start":"10","size":1}]}}}`), &p); err != nil {
		t.Fatal(err)
	}
	pack, err := packFromProduct(p, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if pack.Name != "Brown" || !pack.Animated || len(pack.Stickers) != 4 || pack.Stickers[2] != "52002736" || !pack.ids["10"] {
		t.Fatalf("pack = %+v", pack)
	}
	md := pack.metadata("10")
	if md["STKPKGID"] != "11537" || md["STKID"] != "10" || md["STKVER"] != "3" || md["STKOPT"] != "A" || md["STKHASH"] != "h1" {
		t.Errorf("metadata = %v", md)
	}
	p.ValidUntil = json.Number("1000")
	if _, err := packFromProduct(p, time.Now()); err == nil {
		t.Error("expired pack accepted")
	}
}
