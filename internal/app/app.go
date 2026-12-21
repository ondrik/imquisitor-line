// Package app runs one LINE session: login, chat list, live operations,
// end-to-end encryption and sending. It mirrors the logic of beeper/line's
// pkg/connector (the Matrix bridge) without the bridge framework.
package app

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/beeper/line/pkg/e2ee"
	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

var (
	errNotLoggedIn  = errors.New("not logged in to LINE")
	errUnknownChat  = errors.New("unknown chat")
	errSessionEnded = errors.New("LINE ended the session")
)

const (
	noticeSessionEnded = "LINE ended this session (for example, it was logged out from another device). Log in again."
	noticeMissingKeys  = "LINE encryption keys are missing, so messages can't be decrypted. Log out and log in again."

	maxCachedMessages = 200
	recentMessages    = 50
	olderPageSize     = 50
)

// App is the LINE side of the helper.
type App struct {
	store  *store.Store
	log    zerolog.Logger
	hub    *Hub
	unread *Unread
	http   *http.Client

	mu         sync.Mutex
	sess       *store.Session // nil when there is no saved session
	connected  bool
	notice     string
	run        *run
	login      *loginProc
	loginState LoginState
	qrPNG      []byte
	chats      map[string]*chatEntry
	contacts   map[string]contact
	members    map[string]cachedMembers
	e2ee       *e2ee.Manager
	// ingestSeq counts live changes to chats (messages received or sent,
	// chats read), so that a chat list reload can tell which chats changed after it
	// started.
	ingestSeq int64

	// loginWG tracks the login goroutines; Close waits for them.
	loginWG sync.WaitGroup

	// refreshMu serializes access token refreshes.
	refreshMu sync.Mutex

	keyMu        sync.Mutex
	peerKeys     map[string]peerKey
	noE2EEGroups map[string]time.Time

	reqMu       sync.Mutex
	sentReqSeqs map[int]time.Time

	avatarMu    sync.Mutex
	avatarCache map[string]avatar

	media     *mediaStore
	obsTokens obsTokens

	stickers  ownedList[*stickerPack]
	emoji     ownedList[*emojiPack]
	emojiMeta emojiMetaCache
	previews  linkPreviews

	flowMu     sync.Mutex
	mediaFlows map[string]mediaFlow
}

type chatEntry struct {
	Chat
	picture   string
	lastMsgID string
	checkedID string
	loaded    bool
	messages  []Message
	// older is the cursor for loading messages before the oldest one
	// fetched so far; noMore is set once the start of the chat is reached.
	older  *line.MessageIDWrapper
	noMore bool
	// pending holds live messages that arrived while the chat was not
	// loaded; Messages merges them into the first page it fetches.
	pending []Message
	// seq is the ingestSeq of the chat's last live message; readSeq is the
	// ingestSeq when the chat was last read (here, on another device, or by
	// sending a message).
	seq, readSeq int64
}

type contact struct {
	name    string
	picture string
}

// run is one connected session; it ends on logout or when LINE ends the session.
type run struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // the main goroutine (runSession)
	bg     sync.WaitGroup // helpers started by runSession, waited for by it
}

// New loads the saved session and, if it is logged in, starts connecting.
func New(st *store.Store, log zerolog.Logger) (*App, error) {
	sess, err := st.LoadSession()
	if err != nil {
		return nil, err
	}
	a := &App{
		store:       st,
		log:         log,
		hub:         NewHub(),
		unread:      NewUnread(),
		http:        &http.Client{Timeout: 20 * time.Second},
		sess:        sess,
		loginState:  LoginState{Step: StepIdle},
		chats:       make(map[string]*chatEntry),
		contacts:    make(map[string]contact),
		members:     make(map[string]cachedMembers),
		peerKeys:    make(map[string]peerKey),
		sentReqSeqs: make(map[int]time.Time),
		avatarCache: make(map[string]avatar),
		media:       newMediaStore(),
	}
	if sess.LoggedIn() {
		a.startRun()
	}
	return a, nil
}

// Subscribe returns a channel of events for the browser.
func (a *App) Subscribe() (<-chan Event, func()) { return a.hub.Subscribe() }

// Close stops the session and saves the operation revision.
func (a *App) Close() {
	a.CancelLogin()
	a.loginWG.Wait()
	a.stopRun(true)
}

// Status returns the state for the UI.
func (a *App) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	total := a.unread.Total()
	st := Status{
		LoggedIn:  a.sess.LoggedIn(),
		Connected: a.connected,
		Notice:    a.notice,
		Login:     a.loginState,
		Unread:    total,
		Title:     Title(total),
	}
	if st.LoggedIn {
		st.Name = a.sess.Name
	}
	return st
}

// HasChat reports whether id is a chat in the chat list.
func (a *App) HasChat(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.chats[id]
	return ok
}

// Chats returns the chat list, most recent first.
func (a *App) Chats() []Chat {
	a.mu.Lock()
	out := make([]Chat, 0, len(a.chats))
	for _, c := range a.chats {
		chat := c.Chat
		chat.Unread = a.unread.Get(c.ID)
		if chat.Unread == 0 {
			// The mention was read (here or on another device).
			c.Mentioned, chat.Mentioned = false, false
		}
		chat.HasAvatar = c.picture != ""
		chat.Muted = chat.MutedInLINE || a.mutedLocally(c.ID)
		chat.ReadUntil = nil
		out = append(out, chat)
	}
	a.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastTime != out[j].LastTime {
			return out[i].LastTime > out[j].LastTime
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (a *App) token() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sess == nil {
		return ""
	}
	return a.sess.AccessToken
}

func (a *App) selfMid() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sess == nil {
		return ""
	}
	return a.sess.Mid
}

func (a *App) noE2EE() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sess != nil && a.sess.NoE2EE
}

func (a *App) currentE2EE() *e2ee.Manager {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.e2ee
}

// saveLocked persists the session. a.mu must be held.
func (a *App) saveLocked() {
	if a.sess == nil {
		return
	}
	if err := a.store.SaveSession(a.sess); err != nil {
		a.log.Error().Err(err).Msg("Failed to save session")
	}
}

func (a *App) setConnected(connected bool) {
	a.mu.Lock()
	changed := a.connected != connected
	a.connected = connected
	a.mu.Unlock()
	if changed {
		a.publishStatus()
	}
}

func (a *App) setNotice(notice string) {
	a.mu.Lock()
	changed := a.notice != notice
	a.notice = notice
	a.mu.Unlock()
	if changed {
		a.publishStatus()
	}
}

func (a *App) publishStatus() { a.hub.Publish(Event{Type: EventStatus}) }
func (a *App) publishChats()  { a.hub.Publish(Event{Type: EventChats}) }

func (a *App) publishUnread() {
	total := a.unread.Total()
	a.hub.Publish(Event{Type: EventUnread, Unread: total, Title: Title(total)})
}

// startRun connects the saved session in the background.
func (a *App) startRun() {
	ctx, cancel := context.WithCancel(context.Background())
	r := &run{ctx: ctx, cancel: cancel}
	a.mu.Lock()
	old := a.run
	a.run = r
	a.mu.Unlock()
	if old != nil {
		old.cancel()
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		a.runSession(r)
	}()
}

// stopRun ends the current run. With wait it blocks until the run's
// goroutines are done; it must not wait from inside the run.
func (a *App) stopRun(wait bool) {
	a.mu.Lock()
	r := a.run
	a.run = nil
	a.connected = false
	a.mu.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	if wait {
		r.wg.Wait()
	}
}

// isCurrent reports whether r is still the active run.
func (a *App) isCurrent(r *run) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.run == r && r.ctx.Err() == nil
}

// sessionEnded handles LINE invalidating the session: the tokens are dropped
// but the certificate and keys are kept so the next login of the same account
// can reuse them.
func (a *App) sessionEnded(cause error) {
	a.log.Warn().Str("error", sanitizeError(cause)).Msg("LINE session ended")
	a.mu.Lock()
	if a.sess != nil {
		a.sess.AccessToken, a.sess.RefreshToken = "", ""
		a.saveLocked()
	}
	a.notice = noticeSessionEnded
	a.mu.Unlock()
	a.stopRun(false)
	a.resetChats()
	a.publishStatus()
}

// resetChats forgets the chat list and per-session caches.
func (a *App) resetChats() {
	a.mu.Lock()
	a.chats = make(map[string]*chatEntry)
	a.media.reset()
	a.contacts = make(map[string]contact)
	a.mu.Unlock()
	a.keyMu.Lock()
	a.peerKeys = make(map[string]peerKey)
	a.noE2EEGroups = nil
	a.keyMu.Unlock()
	a.stickers.reset()
	a.emoji.reset()
	a.unread.Reset(nil)
	a.publishChats()
	a.publishUnread()
}

// Logout logs out of LINE and deletes the saved session.
func (a *App) Logout(ctx context.Context) error {
	a.CancelLogin()
	if tok := a.token(); tok != "" {
		if err := newClient(tok).Logout(ctx); err != nil {
			a.log.Warn().Str("error", sanitizeError(err)).Msg("LINE logout request failed")
		}
	}
	a.stopRun(true)
	a.mu.Lock()
	a.sess = nil
	a.notice = ""
	a.mu.Unlock()
	err := a.store.DeleteSession()
	a.resetChats()
	a.publishStatus()
	return err
}
