package app

import (
	"strconv"
	"sync"
)

// Unread tracks per-chat unread counts.
type Unread struct {
	mu     sync.Mutex
	counts map[string]int
}

func NewUnread() *Unread {
	return &Unread{counts: make(map[string]int)}
}

// Reset replaces all counts.
func (u *Unread) Reset(counts map[string]int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.counts = make(map[string]int, len(counts))
	for chat, n := range counts {
		if n > 0 {
			u.counts[chat] = n
		}
	}
}

// Add changes the count of a chat by n (which may be negative); the count
// doesn't go below zero.
func (u *Unread) Add(chat string, n int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.counts[chat] += n
	if u.counts[chat] <= 0 {
		delete(u.counts, chat)
	}
}

// Clear zeroes a chat and reports whether it had unread messages.
func (u *Unread) Clear(chat string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	had := u.counts[chat] > 0
	delete(u.counts, chat)
	return had
}

// Get returns the count of a chat.
func (u *Unread) Get(chat string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.counts[chat]
}

// Total returns the sum over all chats.
func (u *Unread) Total() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	total := 0
	for _, n := range u.counts {
		total += n
	}
	return total
}

// Title is the page title IMquisitor reads the unread count from.
func Title(total int) string {
	if total > 0 {
		return "(" + strconv.Itoa(total) + ") LINE"
	}
	return "LINE"
}
