package app

import "testing"

func TestParseMentions(t *testing.T) {
	text := "Hi @Aiko and @All 😀 @Kenji"
	md := map[string]string{"MENTION": `{"MENTIONEES":[{"S":"21","E":"27","M":"u2"},{"S":"3","E":"8","M":"u1"},{"S":"13","E":"17","A":"1"},{"S":"90","E":"95","M":"u3"}]}`}
	got := parseMentions(md, utf16Len(text))
	if len(got) != 3 || got[0].MID != "u1" || !got[1].All || got[2].MID != "u2" {
		t.Fatalf("parseMentions = %+v", got)
	}
	if !mentionsUser(got, "u2") || !mentionsUser(got[1:2], "u9") || mentionsUser(got[:1], "u9") {
		t.Fatal("mentionsUser")
	}
	if parseMentions(map[string]string{"MENTION": "garbage"}, 10) != nil {
		t.Fatal("garbage parsed")
	}
}

func TestMentionMetadata(t *testing.T) {
	text := "😀 @Aiko hi @All"
	// "😀" is 2 UTF-16 units, so "@Aiko" spans 3..8 and "@All" 12..16.
	meta, err := mentionMetadata(text, []Mention{{Start: 12, End: 16, All: true}, {Start: 3, End: 8, MID: "u1"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"MENTIONEES":[{"S":"3","E":"8","M":"u1"},{"S":"12","E":"16","A":"1"}]}`
	if meta != want {
		t.Fatalf("meta = %s, want %s", meta, want)
	}
	back := parseMentions(map[string]string{"MENTION": meta}, utf16Len(text))
	if len(back) != 2 || back[0].Start != 3 || back[1].End != 16 {
		t.Fatalf("round trip = %+v", back)
	}
	for _, bad := range [][]Mention{
		{{Start: 2, End: 8, MID: "u1"}},                                // not at "@"
		{{Start: 3, End: 40, MID: "u1"}},                               // past the end
		{{Start: 3, End: 8, MID: "c123"}},                              // not a user
		{{Start: 3, End: 8, MID: "u1"}, {Start: 5, End: 9, MID: "u2"}}, // overlapping
	} {
		if _, err := mentionMetadata(text, bad); err == nil {
			t.Errorf("mentionMetadata(%+v) accepted", bad)
		}
	}
	if meta, err := mentionMetadata(text, nil); meta != "" || err != nil {
		t.Fatal("no mentions")
	}
}
