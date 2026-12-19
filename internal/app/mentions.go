package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/beeper/line/pkg/line"
)

// Mention marks "@Name" in a message's text. Start and End count UTF-16 code
// units, as LINE does (and as JavaScript string indices do).
type Mention struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	MID   string `json:"mid,omitempty"`
	// All is set for "@All", which mentions everyone in the chat.
	All bool `json:"all,omitempty"`
	// Me is set when this mention is the user (not sent by the UI).
	Me bool `json:"me,omitempty"`
}

// maxMentions caps the mentions of one sent message.
const maxMentions = 50

// lineMentionee is one entry of LINE's MENTION metadata (see the connector's
// handle_message.go and buildMentionMetadata).
type lineMentionee struct {
	S string `json:"S"`
	E string `json:"E"`
	M string `json:"M,omitempty"`
	A string `json:"A,omitempty"`
}

// parseMentions reads the MENTION metadata of a message whose text has
// textLen UTF-16 code units. Entries outside the text are dropped.
func parseMentions(md map[string]string, textLen int) []Mention {
	raw := md["MENTION"]
	if raw == "" {
		return nil
	}
	var data struct {
		MENTIONEES []lineMentionee `json:"MENTIONEES"`
	}
	if json.Unmarshal([]byte(raw), &data) != nil {
		return nil
	}
	var out []Mention
	for _, e := range data.MENTIONEES {
		start, err1 := strconv.Atoi(e.S)
		end, err2 := strconv.Atoi(e.E)
		if err1 != nil || err2 != nil || start < 0 || end <= start || end > textLen {
			continue
		}
		m := Mention{Start: start, End: end, MID: e.M, All: e.A == "1"}
		if m.MID == "" && !m.All {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}

// mentionMetadata checks mentions chosen in the UI against the text and
// returns LINE's MENTION metadata value ("" when there are none).
func mentionMetadata(text string, mentions []Mention) (string, error) {
	if len(mentions) == 0 {
		return "", nil
	}
	if len(mentions) > maxMentions {
		return "", errors.New("too many mentions")
	}
	units := utf16.Encode([]rune(text))
	sorted := slices.Clone(mentions)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	entries := make([]lineMentionee, 0, len(sorted))
	prevEnd := 0
	for _, m := range sorted {
		if m.Start < prevEnd || m.End <= m.Start || m.End > len(units) || units[m.Start] != '@' {
			return "", errors.New("invalid mention")
		}
		prevEnd = m.End
		e := lineMentionee{S: strconv.Itoa(m.Start), E: strconv.Itoa(m.End)}
		switch {
		case m.All:
			e.A = "1"
		case isUserMID(m.MID):
			e.M = m.MID
		default:
			return "", errors.New("invalid mention")
		}
		entries = append(entries, e)
	}
	data, err := json.Marshal(map[string]any{"MENTIONEES": entries})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// utf16Len is the length of s in UTF-16 code units.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// mentionsUser reports whether the mentions include mid or everyone.
func mentionsUser(mentions []Mention, mid string) bool {
	for _, m := range mentions {
		if m.All || (mid != "" && m.MID == mid) {
			return true
		}
	}
	return false
}

// Member is someone in a group chat, offered when typing "@".
type Member struct {
	MID       string `json:"mid"`
	Name      string `json:"name"`
	HasAvatar bool   `json:"has_avatar,omitempty"`
}

// membersTTL is how long a chat's member list is reused.
const membersTTL = 10 * time.Minute

type cachedMembers struct {
	mids []string
	at   time.Time
}

// Members returns the other members of a group or room, sorted by name.
func (a *App) Members(ctx context.Context, chatID string) ([]Member, error) {
	a.mu.Lock()
	_, known := a.chats[chatID]
	cached, fresh := a.members[chatID]
	a.mu.Unlock()
	if !known {
		return nil, errUnknownChat
	}
	mids := cached.mids
	if !fresh || time.Since(cached.at) > membersTTL {
		var err error
		if mids, err = a.fetchMembers(ctx, chatID); err != nil {
			return nil, err
		}
		a.mu.Lock()
		a.members[chatID] = cachedMembers{mids: mids, at: time.Now()}
		a.mu.Unlock()
	}
	self := a.selfMid()
	others := make([]string, 0, len(mids))
	for _, mid := range mids {
		if mid != self && isUserMID(mid) {
			others = append(others, mid)
		}
	}
	a.ensureContacts(ctx, others)
	out := make([]Member, 0, len(others))
	for _, mid := range others {
		name, pic := a.contactInfo(mid)
		out = append(out, Member{MID: mid, Name: name, HasAvatar: pic})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (a *App) fetchMembers(ctx context.Context, chatID string) ([]string, error) {
	var mids []string
	switch {
	case isGroupMID(chatID) && strings.HasPrefix(strings.ToLower(chatID), "r"):
		res, err := callResult(a, ctx, func(c *line.Client) ([]line.Room, error) {
			return c.GetRoomsV2([]string{chatID})
		})
		if err != nil {
			return nil, err
		}
		if len(res) > 0 {
			for mid := range res[0].MemberMids {
				mids = append(mids, mid)
			}
		}
	case isGroupMID(chatID):
		res, err := callResult(a, ctx, func(c *line.Client) (*line.GetChatsResponse, error) {
			return c.GetChats([]string{chatID}, true, false)
		})
		if err != nil {
			return nil, err
		}
		for _, chat := range res.Chats {
			if chat.Extra.GroupExtra != nil {
				for mid := range chat.Extra.GroupExtra.MemberMids {
					mids = append(mids, mid)
				}
			}
		}
	default:
		// 1:1 chats: the other person.
		mids = []string{chatID}
	}
	sort.Strings(mids)
	return mids, nil
}
