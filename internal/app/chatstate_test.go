package app

import (
	"encoding/json"
	"testing"

	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

func TestReadReceipts(t *testing.T) {
	a := newReactionTestApp(t)
	events, stop := a.Subscribe()
	defer stop()
	a.handleReadOp(line.Operation{Type: opReadReceipt, Param1: "c1", Param2: "u2", Param3: "101", CreatedTime: json.Number("5000")})
	evt := next(t, events)
	if evt.Type != EventRead || evt.Chat != "c1" || evt.Reads["u2"] != 5000 {
		t.Fatalf("read event = %+v", evt)
	}
	// An older read doesn't move it back; reads by the user are ignored.
	a.handleReadOp(line.Operation{Type: opReadReceipt, Param1: "c1", Param2: "u2", CreatedTime: json.Number("4000")})
	if r := a.Reads("c1"); r["u2"] != 5000 {
		t.Errorf("reads = %v", r)
	}
	// In 1:1 chats LINE may name the reader's side.
	a.chats["u3"] = &chatEntry{Chat: Chat{ID: "u3"}}
	a.handleReadOp(line.Operation{Type: opReadReceipt, Param1: "", Param2: "u3", CreatedTime: json.Number("7000")})
	if r := a.Reads("u3"); r["u3"] != 7000 {
		t.Errorf("1:1 reads = %v", r)
	}
}

func TestMuting(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := newReactionTestApp(t)
	a.store = st
	a.sess = &store.Session{Mid: "u1"}
	if err := a.SetMuted("c1", true); err != nil {
		t.Fatal(err)
	}
	if c := a.Chats(); !c[0].Muted && !c[1].Muted {
		t.Errorf("chat not muted: %+v", c)
	}
	saved, err := st.LoadSession()
	if err != nil || len(saved.MutedChats) != 1 || saved.MutedChats[0] != "c1" {
		t.Errorf("saved mutes = %+v, %v", saved, err)
	}
	// Reactions to the user's messages in a muted chat aren't notified.
	events, stop := a.Subscribe()
	defer stop()
	a.handleReactionOp(t.Context(), reactionOp(opReactionOther, "100", "u2", `{"chatMid":"c1","curr":{"predefinedReactionType":3}}`))
	if evt := next(t, events); evt.Notify {
		t.Errorf("muted chat notified: %+v", evt)
	}
	if err := a.SetMuted("c1", false); err != nil || a.mutedLocally("c1") {
		t.Errorf("unmute: %v", err)
	}
	if err := a.SetMuted("nope", true); err == nil {
		t.Error("muting an unknown chat worked")
	}
}

func TestInvitedChatHasNoMessages(t *testing.T) {
	a := newReactionTestApp(t)
	a.chats["c9"] = &chatEntry{Chat: Chat{ID: "c9", Group: true, Invited: true}}
	msgs, err := a.Messages(t.Context(), "c9")
	if err != nil || len(msgs) != 0 {
		t.Errorf("messages of invited chat: %v %v", msgs, err)
	}
	if err := a.checkInvited("c1"); err == nil {
		t.Error("c1 isn't an invitation")
	}
	a.dropChat("c9")
	if a.chats["c9"] != nil {
		t.Error("declined invitation still listed")
	}
}

func TestRichContent(t *testing.T) {
	// "Hi (brown)!" with the emoji at UTF-16 3..10, in E2EE body and plain metadata.
	body := `{"text":"Hi (brown)!","REPLACE":{"sticon":{"resources":[{"S":3,"E":10,"productId":"5ac1bfd5040ab15980c9b435","sticonId":"001"}]}}}`
	got := inlineEmoji(body, nil, 11)
	if len(got) != 1 || got[0] != (InlineEmoji{Start: 3, End: 10, Product: "5ac1bfd5040ab15980c9b435", Emoji: "001"}) {
		t.Errorf("E2EE emoji = %+v", got)
	}
	md := map[string]string{"REPLACE": `{"sticon":{"resources":[{"S":3,"E":10,"productId":"p","sticonId":"1"},{"S":5,"E":12,"productId":"p","sticonId":"2"},{"S":0,"E":99,"productId":"p","sticonId":"3"},{"S":0,"E":2,"productId":"../x","sticonId":"4"}]}}`}
	if got := inlineEmoji("Hi (brown)!", md, 11); len(got) != 1 || got[0].Emoji != "1" {
		t.Errorf("metadata emoji (overlaps, out of range and bad IDs dropped) = %+v", got)
	}

	msg := &line.Message{ContentType: contentLocation, Location: &line.MessageLocation{Title: "Tower", Latitude: 35.6, Longitude: 139.7}}
	if l := locationOf(msg, ""); l == nil || l.Title != "Tower" || l.Lat != 35.6 {
		t.Errorf("location = %+v", l)
	}
	if l := locationOf(&line.Message{}, `{"location":{"title":"X","latitude":1,"longitude":2}}`); l == nil || l.Lon != 2 {
		t.Errorf("E2EE location = %+v", l)
	}
	if l := locationOf(&line.Message{Location: &line.MessageLocation{Latitude: 99, Longitude: 1}}, ""); l != nil {
		t.Errorf("invalid location accepted: %+v", l)
	}
	if c := contactOf(map[string]string{"mid": "u5", "displayName": "Carol"}); c.MID != "u5" || c.Name != "Carol" {
		t.Errorf("contact = %+v", c)
	}
	if c := contactOf(map[string]string{"mid": "c5"}); c.MID != "" || c.Name != "LINE user" {
		t.Errorf("contact with a group MID = %+v", c)
	}
	if p := postOf(map[string]string{"serviceType": "AB", "albumName": "Trip"}); p.Kind != "album" || p.Title != "Trip" {
		t.Errorf("album = %+v", p)
	}
	if p := postOf(map[string]string{"serviceType": "GB", "text": "Plan"}); p.Kind != "note" || p.Text != "Plan" {
		t.Errorf("note = %+v", p)
	}
}

func TestLineImageURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://obs.line-scdn.net/abc":          true,
		"https://profile.line-apps.com/x":        true,
		"http://obs.line-scdn.net/abc":           false,
		"https://evil.example/obs.line-scdn.net": false,
		"https://192.168.1.1/x":                  false,
		"https://line-scdn.net.evil.example/":    false,
	} {
		if got := lineImageURL(u); got != want {
			t.Errorf("lineImageURL(%q) = %v", u, got)
		}
	}
}
