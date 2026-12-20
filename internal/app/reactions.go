package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/beeper/line/pkg/line"
)

// Reaction operations on the stream, as in the connector's consts.go: 139 is
// the user's own reaction (from any device), 140 someone else's.
const (
	opReactionSelf  = 139
	opReactionOther = 140
)

// Reaction is one person's reaction to a message. LINE allows one reaction
// per person and message: one of the six standard ones (Type) or a LINE
// emoji (Product and Emoji, shown from /api/sticon/{product}/{emoji}).
type Reaction struct {
	From string `json:"from"`
	Name string `json:"name"`
	Me   bool   `json:"me,omitempty"`
	// Type is the standard reaction (2 like … 7 angry), 0 for a LINE emoji.
	Type    int    `json:"type,omitempty"`
	Product string `json:"product,omitempty"`
	Emoji   string `json:"emoji,omitempty"`
}

// ReactionChoice is what the user reacts with; the zero value removes the
// user's reaction.
type ReactionChoice struct {
	Type    int    `json:"type,omitempty"`
	Product string `json:"product,omitempty"`
	Emoji   string `json:"emoji,omitempty"`
}

// ReactionOption is one entry of the reaction picker.
type ReactionOption struct {
	Type    int    `json:"type,omitempty"`
	Product string `json:"product,omitempty"`
	Emoji   string `json:"emoji,omitempty"`
	// Alt is the Unicode emoji the option stands for.
	Alt string `json:"alt"`
}

// ReactionOptions lists the standard reactions, then the LINE emoji that
// everyone can react with.
func ReactionOptions() []ReactionOption {
	out := make([]ReactionOption, 0, len(standardReactionOrder)+len(lineEmojiReactions))
	for _, t := range standardReactionOrder {
		out = append(out, ReactionOption{Type: t, Alt: line.PredefinedReactionEmoji[t]})
	}
	for _, e := range lineEmojiReactions {
		out = append(out, ReactionOption{Product: e.product, Emoji: e.emoji, Alt: e.alt})
	}
	return out
}

var standardReactionOrder = []int{2, 3, 4, 5, 6, 7}

// lineAssetID matches LINE sticker, emoji and product IDs (as the connector's
// imagepack.go checks them).
var lineAssetID = regexp.MustCompile(`^[0-9A-Za-z]{1,32}$`)

func (c ReactionChoice) validate() error {
	switch {
	case c.Type == 0 && c.Product == "" && c.Emoji == "":
		return nil
	case c.Type != 0:
		if _, ok := line.PredefinedReactionEmoji[c.Type]; !ok || c.Product != "" || c.Emoji != "" {
			return errors.New("unknown reaction")
		}
		return nil
	case lineAssetID.MatchString(c.Product) && lineAssetID.MatchString(c.Emoji):
		return nil
	}
	return errors.New("unknown reaction")
}

func (c ReactionChoice) lineType() line.ReactionType {
	if c.Type != 0 {
		return line.ReactionType{PredefinedReactionType: c.Type}
	}
	// As the connector sends emoji reactions (parseLineSticonURL).
	return line.ReactionType{PaidReactionType: &line.PaidReactionType{
		ProductID: c.Product, EmojiID: c.Emoji, ResourceType: 1, Version: 1}}
}

// reactionFrom converts a LINE reaction type; ok is false for unknown ones.
func reactionFrom(mid string, t line.ReactionType) (Reaction, bool) {
	r := Reaction{From: mid}
	switch {
	case t.PaidReactionType != nil:
		if !lineAssetID.MatchString(t.PaidReactionType.ProductID) || !lineAssetID.MatchString(t.PaidReactionType.EmojiID) {
			return r, false
		}
		r.Product, r.Emoji = t.PaidReactionType.ProductID, t.PaidReactionType.EmojiID
	case t.PredefinedReactionType != 0:
		if _, ok := line.PredefinedReactionEmoji[t.PredefinedReactionType]; !ok {
			return r, false
		}
		r.Type = t.PredefinedReactionType
	default:
		return r, false
	}
	return r, true
}

// convertReactions converts the reactions embedded in a fetched message.
func (a *App) convertReactions(list []line.MessageReaction, self string) []Reaction {
	var out []Reaction
	for _, lr := range list {
		if !isUserMID(lr.FromUserMID) {
			continue
		}
		r, ok := reactionFrom(lr.FromUserMID, lr.ReactionType)
		if !ok {
			continue
		}
		out = withReaction(out, a.named(r, self))
	}
	return out
}

func (a *App) named(r Reaction, self string) Reaction {
	r.Me = self != "" && r.From == self
	if r.Me {
		r.Name = "You"
	} else {
		r.Name = a.contactName(r.From)
	}
	return r
}

// withReaction returns list with r as r.From's only reaction (a new slice).
func withReaction(list []Reaction, r Reaction) []Reaction {
	out := withoutReaction(list, r.From)
	return append(out, r)
}

// withoutReaction returns list without mid's reaction (a new slice).
func withoutReaction(list []Reaction, mid string) []Reaction {
	out := make([]Reaction, 0, len(list)+1)
	for _, r := range list {
		if r.From != mid {
			out = append(out, r)
		}
	}
	return out
}

// handleReactionOp applies a reaction (or its removal) from the stream.
func (a *App) handleReactionOp(ctx context.Context, op line.Operation) {
	p, err := line.ParseReactionParam2(op.Param2)
	if err != nil || p.ChatMid == "" || !validMessageID(op.Param1) {
		a.log.Debug().Msg("Ignoring a reaction operation that could not be parsed")
		return
	}
	self := a.selfMid()
	// As the connector's resolveReactionSenderMID: 139 is always the user;
	// 140 names the sender in param3, which only 1:1 chats may leave out.
	sender := ""
	switch {
	case op.Type == opReactionSelf:
		sender = self
	case isUserMID(op.Param3):
		sender = op.Param3
	case op.Param3 == "" && isUserMID(p.ChatMid):
		sender = p.ChatMid
	}
	if sender == "" {
		return
	}
	var r *Reaction
	if p.Curr != nil {
		t := line.ReactionType{PaidReactionType: p.Curr.PaidReactionType}
		if t.PaidReactionType == nil && p.Curr.PredefinedReactionType != nil && p.Curr.PredefinedReactionType.Set {
			t.PredefinedReactionType = p.Curr.PredefinedReactionType.Val
		}
		conv, ok := reactionFrom(sender, t)
		if !ok {
			return
		}
		if sender != self {
			a.ensureContacts(ctx, []string{sender})
		}
		conv = a.named(conv, self)
		r = &conv
	}
	a.applyReaction(chatIDForReaction(p.ChatMid, sender, self), op.Param1, sender, r)
}

// chatIDForReaction is the chat a reaction belongs to: in a 1:1 chat LINE
// names the reacting side's chat, which for the other person's reactions is
// our own MID.
func chatIDForReaction(chatMid, sender, self string) string {
	if chatMid == self && isUserMID(sender) && sender != self {
		return sender
	}
	return chatMid
}

// applyReaction sets (r != nil) or removes the reaction of mid on a cached
// message and tells the browser. A reaction from someone else to one of the
// user's messages is notified.
func (a *App) applyReaction(chatID, msgID, mid string, r *Reaction) {
	a.mu.Lock()
	chat := a.chats[chatID]
	if chat == nil {
		a.mu.Unlock()
		return
	}
	i := slices.IndexFunc(chat.messages, func(m Message) bool { return m.ID == msgID })
	if i < 0 {
		a.mu.Unlock()
		return
	}
	m := &chat.messages[i]
	before := m.Reactions
	if r != nil {
		m.Reactions = withReaction(m.Reactions, *r)
	} else {
		m.Reactions = withoutReaction(m.Reactions, mid)
	}
	if len(m.Reactions) == 0 {
		m.Reactions = nil
	}
	changed := !slices.Equal(before, m.Reactions)
	evt := Event{Type: EventReaction, Chat: chatID, ID: msgID, Reactions: m.Reactions,
		ChatName: chat.Name, Group: chat.Group}
	if r != nil && !r.Me && m.FromMe && changed && !chat.MutedInLINE && !a.mutedLocallyLocked(chatID) {
		evt.Notify = true
		evt.Text = r.Name + " reacted " + reactionText(*r) + " to: " + previewText(Message{Text: m.Text})
	}
	a.mu.Unlock()
	if changed {
		a.hub.Publish(evt)
	}
}

// reactionText is a reaction as text, for notifications.
func reactionText(r Reaction) string {
	if r.Type != 0 {
		return line.PredefinedReactionEmoji[r.Type]
	}
	for _, e := range lineEmojiReactions {
		if e.product == r.Product && e.emoji == r.Emoji {
			return e.alt
		}
	}
	return "with an emoji"
}

// React sets the user's reaction to a message, or removes it when choice is
// the zero value.
func (a *App) React(ctx context.Context, chatID, msgID string, choice ReactionChoice) error {
	if !validMessageID(msgID) {
		return errors.New("invalid message")
	}
	if err := choice.validate(); err != nil {
		return err
	}
	self := a.selfMid()
	if self == "" {
		return errNotLoggedIn
	}
	a.mu.Lock()
	known := a.chats[chatID] != nil
	a.mu.Unlock()
	if !known {
		return errUnknownChat
	}
	seq := a.nextReqSeq(false)
	remove := choice == ReactionChoice{}
	err := a.call(ctx, func(c *line.Client) error {
		if remove {
			return c.CancelReaction(seq, msgID)
		}
		return c.React(seq, msgID, choice.lineType())
	})
	switch {
	case err != nil && line.IsSticonNotOwned(err):
		return errors.New("you don't own this LINE emoji, so it can't be used as a reaction")
	case err != nil && line.IsInvalidPaidReactionType(err):
		return errors.New("LINE doesn't accept this emoji as a reaction")
	case err != nil:
		return fmt.Errorf("reaction failed: %w", err)
	}
	if remove {
		a.applyReaction(chatID, msgID, self, nil)
		return nil
	}
	r, _ := reactionFrom(self, choice.lineType())
	r = a.named(r, self)
	a.applyReaction(chatID, msgID, self, &r)
	return nil
}

// Sticon returns the picture of a LINE emoji.
func (a *App) Sticon(ctx context.Context, product, emoji string) ([]byte, string, error) {
	if !lineAssetID.MatchString(product) || !lineAssetID.MatchString(emoji) {
		return nil, "", ErrUnknownMedia
	}
	key := "sticon/" + product + "/" + emoji
	if c, ok := a.media.cached(key); ok {
		return c.data, c.mime, nil
	}
	data, mime, err := a.fetchImage(ctx, "https://stickershop.line-scdn.net/sticonshop/v1/sticon/"+product+"/android/"+emoji+".png")
	if err != nil {
		return nil, "", fmt.Errorf("download LINE emoji: %w", err)
	}
	a.media.store(key, cachedMedia{data: data, mime: mime})
	return data, mime, nil
}

// The LINE emoji packs the connector maps Unicode emoji reactions to.
const (
	lineOriginalEmojiProduct = "670e0cce840a8236ddd4ee4c"
	lineTrialEmojiProduct    = "5ac1bfd5040ab15980c9b435"
)

type lineEmojiReaction struct{ product, emoji, alt string }

// lineEmojiReactions is the connector's lineEmojiReactionURLs table
// (beeper/line pkg/connector/reaction.go, MIT), one entry per LINE emoji.
var lineEmojiReactions = []lineEmojiReaction{
	{lineOriginalEmojiProduct, "064", "\U0001F40D"},
	{lineOriginalEmojiProduct, "068", "\U0001F43C"},
	{lineOriginalEmojiProduct, "077", "\U0001F642"},
	{lineOriginalEmojiProduct, "078", "\U0001F60A"},
	{lineOriginalEmojiProduct, "079", "\U0001F604"},
	{lineTrialEmojiProduct, "001", "\U0001F60D"},
	{lineTrialEmojiProduct, "002", "\U0001F606"},
	{lineTrialEmojiProduct, "012", "\U0001F60C"},
	{lineOriginalEmojiProduct, "080", "\U0001F602"},
	{lineOriginalEmojiProduct, "081", "\U0001F979"},
	{lineTrialEmojiProduct, "029", "\U0001F632"},
	{lineTrialEmojiProduct, "036", "\U0001F611"},
	{lineOriginalEmojiProduct, "082", "\U0001F61A"},
	{lineOriginalEmojiProduct, "083", "\U0001F607"},
	{lineOriginalEmojiProduct, "084", "\U0001F970"},
	{lineTrialEmojiProduct, "011", "\U0001F609"},
	{lineOriginalEmojiProduct, "085", "\U0001F61D"},
	{lineOriginalEmojiProduct, "086", "\U0001F60E"},
	{lineOriginalEmojiProduct, "087", "\U0001F97A"},
	{lineOriginalEmojiProduct, "088", "\U0001F641"},
	{lineOriginalEmojiProduct, "089", "\U0001F62E"},
	{lineOriginalEmojiProduct, "090", "\U0001F627"},
	{lineOriginalEmojiProduct, "092", "\U0001F622"},
	{lineOriginalEmojiProduct, "093", "\U0001F62D"},
	{lineOriginalEmojiProduct, "094", "\U0001F620"},
	{lineOriginalEmojiProduct, "095", "\U0001F635"},
	{lineTrialEmojiProduct, "129", "\U0001F616"},
	{lineTrialEmojiProduct, "135", "\U0001F624"},
	{lineOriginalEmojiProduct, "097", "\U0001F613"},
	{lineOriginalEmojiProduct, "098", "\U0001F60F"},
	{lineTrialEmojiProduct, "141", "\U0001F612"},
	{lineTrialEmojiProduct, "142", "\U0001FAE8"},
	{lineTrialEmojiProduct, "146", "\U0001F978"},
	{lineOriginalEmojiProduct, "099", "\U0001F605"},
	{lineOriginalEmojiProduct, "100", "\U0001F633"},
	{lineOriginalEmojiProduct, "101", "\U0001F631"},
	{lineOriginalEmojiProduct, "102", "\U0001F972"},
	{lineOriginalEmojiProduct, "103", "\U0001F62A"},
	{lineOriginalEmojiProduct, "104", "\U0001F924"},
	{lineOriginalEmojiProduct, "105", "\U0001F971"},
	{lineOriginalEmojiProduct, "107", "\U0001F92E"},
	{lineOriginalEmojiProduct, "108", "\U0001F637"},
	{lineOriginalEmojiProduct, "109", "\U0001F621"},
	{lineOriginalEmojiProduct, "110", "\U0001F608"},
	{lineOriginalEmojiProduct, "118", "\U0001F914"},
	{lineOriginalEmojiProduct, "125", "\U0001FAE0"},
	{lineOriginalEmojiProduct, "143", "\U0001F44D"},
	{lineOriginalEmojiProduct, "144", "\U0001F44E"},
	{lineOriginalEmojiProduct, "145", "\U0001F91E"},
	{lineOriginalEmojiProduct, "146", "\u270C"},
	{lineTrialEmojiProduct, "246", "\U0001F442"},
	{lineTrialEmojiProduct, "245", "\U0001F443"},
	{lineTrialEmojiProduct, "247", "\U0001F444"},
	{lineOriginalEmojiProduct, "147", "\U0001F44B"},
	{lineOriginalEmojiProduct, "148", "\U0001F64F"},
	{lineOriginalEmojiProduct, "130", "\U0001F647"},
	{lineOriginalEmojiProduct, "149", "\U0001F4AA"},
	{lineOriginalEmojiProduct, "150", "\U0001FAF6"},
	{lineOriginalEmojiProduct, "151", "\U0001F448"},
	{lineOriginalEmojiProduct, "152", "\U0001F449"},
	{lineOriginalEmojiProduct, "153", "\U0001F918"},
	{lineOriginalEmojiProduct, "154", "\U0001F44C"},
	{lineOriginalEmojiProduct, "155", "\U0001F44A"},
	{lineOriginalEmojiProduct, "156", "\U0001FAF0"},
	{lineOriginalEmojiProduct, "157", "\U0001F431"},
	{lineOriginalEmojiProduct, "158", "\U0001F436"},
	{lineOriginalEmojiProduct, "159", "\U0001F385"},
	{lineOriginalEmojiProduct, "160", "\U0001F47B"},
	{lineOriginalEmojiProduct, "161", "\U0001F921"},
	{lineOriginalEmojiProduct, "162", "\U0001F47D"},
	{lineOriginalEmojiProduct, "163", "\U0001F4A9"},
	{lineOriginalEmojiProduct, "164", "\U0001F4B0"},
	{lineOriginalEmojiProduct, "165", "\u2764"},
	{lineOriginalEmojiProduct, "166", "\U0001F494"},
	{lineTrialEmojiProduct, "224", "\U0001F495"},
	{lineTrialEmojiProduct, "225", "\U0001F496"},
	{lineTrialEmojiProduct, "226", "\U0001F497"},
	{lineTrialEmojiProduct, "227", "\U0001F498"},
	{lineOriginalEmojiProduct, "167", "\U0001F525"},
	{lineOriginalEmojiProduct, "168", "\u2728"},
	{lineOriginalEmojiProduct, "169", "\U0001F4A6"},
	{lineOriginalEmojiProduct, "170", "\U0001F3B5"},
	{lineOriginalEmojiProduct, "171", "\U0001F3B6"},
	{lineOriginalEmojiProduct, "172", "\U0001F389"},
	{lineOriginalEmojiProduct, "173", "\U0001F34E"},
	{lineOriginalEmojiProduct, "174", "\U0001F34C"},
	{lineOriginalEmojiProduct, "175", "\U0001F966"},
	{lineOriginalEmojiProduct, "176", "\U0001F35E"},
	{lineOriginalEmojiProduct, "177", "\U0001F356"},
	{lineOriginalEmojiProduct, "178", "\U0001F354"},
	{lineOriginalEmojiProduct, "179", "\U0001F366"},
	{lineOriginalEmojiProduct, "180", "\U0001F382"},
	{lineOriginalEmojiProduct, "181", "\u2615"},
	{lineOriginalEmojiProduct, "182", "\U0001F964"},
	{lineOriginalEmojiProduct, "183", "\U0001F37A"},
	{lineOriginalEmojiProduct, "184", "\u2600"},
	{lineOriginalEmojiProduct, "185", "\u2B50"},
	{lineOriginalEmojiProduct, "186", "\U0001F319"},
	{lineOriginalEmojiProduct, "187", "\U0001F338"},
	{lineOriginalEmojiProduct, "188", "\U0001FAB4"},
	{lineOriginalEmojiProduct, "189", "\U0001F332"},
	{lineOriginalEmojiProduct, "190", "\U0001F30A"},
	{lineOriginalEmojiProduct, "191", "\u26F0"},
	{lineOriginalEmojiProduct, "192", "\U0001F30D"},
	{lineOriginalEmojiProduct, "193", "\U0001F697"},
	{lineOriginalEmojiProduct, "194", "\U0001F691"},
	{lineOriginalEmojiProduct, "195", "\u26BD"},
	{lineOriginalEmojiProduct, "196", "\U0001F3A4"},
	{lineOriginalEmojiProduct, "197", "\U0001F3B8"},
	{lineOriginalEmojiProduct, "198", "\U0001F6E0"},
	{lineOriginalEmojiProduct, "199", "\U0001F552"},
	{lineOriginalEmojiProduct, "200", "\u2705"},
	{lineOriginalEmojiProduct, "201", "\u274C"},
	{lineOriginalEmojiProduct, "202", "0\u20E3"},
	{lineOriginalEmojiProduct, "203", "1\u20E3"},
	{lineOriginalEmojiProduct, "204", "2\u20E3"},
	{lineOriginalEmojiProduct, "205", "3\u20E3"},
	{lineOriginalEmojiProduct, "206", "4\u20E3"},
	{lineOriginalEmojiProduct, "207", "5\u20E3"},
	{lineOriginalEmojiProduct, "208", "6\u20E3"},
	{lineOriginalEmojiProduct, "209", "7\u20E3"},
	{lineOriginalEmojiProduct, "210", "8\u20E3"},
	{lineOriginalEmojiProduct, "211", "9\u20E3"},
}
