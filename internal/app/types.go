package app

// Status is the overall state shown by the web UI.
type Status struct {
	LoggedIn  bool       `json:"logged_in"`
	Connected bool       `json:"connected"`
	Name      string     `json:"name,omitempty"`
	Notice    string     `json:"notice,omitempty"`
	Login     LoginState `json:"login"`
	Unread    int        `json:"unread"`
	Title     string     `json:"title"`
}

// Login steps.
const (
	StepIdle      = "idle"
	StepStarting  = "starting"
	StepQR        = "qr"
	StepPIN       = "pin"
	StepFinishing = "finishing"
	StepError     = "error"
)

// LoginState describes an ongoing login attempt.
type LoginState struct {
	Method string `json:"method,omitempty"` // "qr" or "email"
	Step   string `json:"step"`
	PIN    string `json:"pin,omitempty"`
	Error  string `json:"error,omitempty"`
	// QRSeq changes whenever a new QR code is available.
	QRSeq int `json:"qr_seq,omitempty"`
}

// Chat is one entry of the chat list.
type Chat struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Group     bool   `json:"group"`
	HasAvatar bool   `json:"has_avatar"`
	Unread    int    `json:"unread"`
	LastTime  int64  `json:"last_time,omitempty"`
	Preview   string `json:"preview,omitempty"`
	// PreviewSticker is the ID of the last message when it is a sticker; the
	// chat list shows it from /api/media/{id} instead of the "[Sticker]" text.
	PreviewSticker string `json:"preview_sticker,omitempty"`
	// PreviewEmoji are the LINE emoji in Preview (offsets in Preview, which
	// may start with "You: "), shown as pictures as in the chat.
	PreviewEmoji []InlineEmoji `json:"preview_emoji,omitempty"`
	// Mentioned is set while an unread message mentions the user.
	Mentioned bool `json:"mentioned,omitempty"`
	// Muted chats don't notify (except mentions of the user). MutedInLINE
	// is set for groups muted in the LINE apps, which the helper can't unmute.
	Muted       bool `json:"muted,omitempty"`
	MutedInLINE bool `json:"muted_line,omitempty"`
	// Invited is set for groups the user is invited to but hasn't joined.
	Invited   bool   `json:"invited,omitempty"`
	InvitedBy string `json:"invited_by,omitempty"`
	// ReadUntil maps people who read the chat to the time they last read it
	// (only reads seen since the helper started).
	ReadUntil map[string]int64 `json:"read_until,omitempty"`
}

// Message is a chat message as shown by the web UI.
type Message struct {
	ID         string `json:"id"`
	ChatID     string `json:"chat"`
	From       string `json:"from"`
	SenderName string `json:"sender_name"`
	// SenderAvatar is true when /api/user-avatar/{from} serves the sender's picture.
	SenderAvatar bool   `json:"sender_avatar,omitempty"`
	FromMe       bool   `json:"from_me"`
	Time         int64  `json:"time"`
	Text         string `json:"text"`
	// Placeholder marks text that stands in for content the UI can't show,
	// like "[Sticker]" or "[Could not decrypt]".
	Placeholder bool `json:"placeholder,omitempty"`
	// Media is set for pictures and videos, served by /api/media/{id}.
	Media *MediaInfo `json:"media,omitempty"`
	// Mentions are the "@Name" ranges of a text message.
	Mentions []Mention `json:"mentions,omitempty"`
	// MentionsMe is set when someone else's message mentions the user (or everyone).
	MentionsMe bool `json:"mentions_me,omitempty"`
	// ReplyTo is the ID of the message this one replies to (the UI quotes it).
	ReplyTo string `json:"reply_to,omitempty"`
	// Call is set for call events; Text then describes the call.
	Call *CallInfo `json:"call,omitempty"`
	// Emoji are LINE emoji in a text message.
	Emoji []InlineEmoji `json:"emoji,omitempty"`
	// Location, Contact and Post describe those kinds of messages.
	Location *LocationInfo `json:"location,omitempty"`
	Contact  *ContactCard  `json:"contact,omitempty"`
	Post     *PostInfo     `json:"post,omitempty"`
	// Reactions are the reactions to the message, one per person.
	Reactions []Reaction `json:"reactions,omitempty"`
}

// CallInfo describes a voice or video call shown in a chat.
type CallInfo struct {
	Video bool `json:"video,omitempty"`
	// Seconds is the call's length; 0 for missed and unanswered calls.
	Seconds int `json:"seconds,omitempty"`
}

// Event types pushed to the browser.
const (
	EventStatus  = "status"  // Status changed; refetch /api/state.
	EventChats   = "chats"   // Chat list changed; refetch /api/chats.
	EventMessage = "message" // New message in Chat.
	EventUnsend  = "unsend"  // Message ID in Chat was unsent.
	EventUnread  = "unread"  // Total unread count / title changed.
	// EventReaction: the reactions to message ID in Chat are now Reactions.
	EventReaction = "reaction"
	// EventInvite: the user was invited to group Chat (Text says by whom).
	EventInvite = "invite"
	// EventRead: Reads maps readers of Chat to the time they read it until.
	EventRead = "read"
)

// Event is pushed to the browser over server-sent events.
type Event struct {
	Type     string   `json:"type"`
	Chat     string   `json:"chat,omitempty"`
	ChatName string   `json:"chat_name,omitempty"`
	Group    bool     `json:"group,omitempty"`
	Message  *Message `json:"message,omitempty"`
	ID       string   `json:"id,omitempty"`
	Notify   bool     `json:"notify,omitempty"`
	Unread   int      `json:"unread,omitempty"`
	Title    string   `json:"title,omitempty"`
	// Reactions and Text (a notification's body) for EventReaction.
	Reactions []Reaction       `json:"reactions,omitempty"`
	Text      string           `json:"text,omitempty"`
	Reads     map[string]int64 `json:"reads,omitempty"`
}
