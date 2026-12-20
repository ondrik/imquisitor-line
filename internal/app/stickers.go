package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beeper/line/pkg/line"
)

// StickerPack is one of the user's sticker packs, for the sticker picker.
type StickerPack struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Stickers []string `json:"stickers"`
	// Animated packs show a still picture in the picker.
	Animated bool `json:"animated,omitempty"`
}

// stickerPack is what sending a sticker of the pack needs (STKVER, STKOPT,
// STKHASH), as the connector's productStickers works it out.
type stickerPack struct {
	StickerPack
	version, option, hash string
	ids                   map[string]bool
}

// ownedList caches a list fetched from the LINE shop (the user's sticker or
// LINE emoji packs) for a while; concurrent callers share one fetch.
type ownedList[T any] struct {
	mu    sync.Mutex
	items []T
	// fetched is when items were fetched; fetching is closed when the
	// running fetch ends.
	fetched  time.Time
	fetching chan struct{}
}

const (
	stickerPacksTTL    = 10 * time.Minute
	maxStickersPerPack = 1000
)

// get returns the cached list, or fetches it when it is older than
// stickerPacksTTL or refresh is set.
func (s *ownedList[T]) get(ctx context.Context, refresh bool, fetch func(context.Context) ([]T, error)) ([]T, error) {
	for {
		s.mu.Lock()
		if !refresh && s.items != nil && time.Since(s.fetched) < stickerPacksTTL {
			items := s.items
			s.mu.Unlock()
			return items, nil
		}
		if pending := s.fetching; pending != nil {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-pending:
			}
			refresh = false
			continue
		}
		s.fetching = make(chan struct{})
		s.mu.Unlock()
		break
	}
	items, err := fetch(ctx)
	s.mu.Lock()
	close(s.fetching)
	s.fetching = nil
	if err == nil {
		s.items, s.fetched = items, time.Now()
	}
	s.mu.Unlock()
	return items, err
}

// reset forgets the list (after logging out).
func (s *ownedList[T]) reset() {
	s.mu.Lock()
	s.items = nil
	s.mu.Unlock()
}

// StickerPacks lists the sticker packs the user owns (fetched from the LINE
// shop, cached for a while).
func (a *App) StickerPacks(ctx context.Context) ([]StickerPack, error) {
	packs, err := a.ownedStickerPacks(ctx, false)
	if err != nil {
		return nil, err
	}
	out := make([]StickerPack, len(packs))
	for i, p := range packs {
		out[i] = p.StickerPack
	}
	return out, nil
}

func (a *App) ownedStickerPacks(ctx context.Context, refresh bool) ([]*stickerPack, error) {
	return a.stickers.get(ctx, refresh, a.fetchStickerPacks)
}

// shopRegion is the user's LINE shop region, which listing owned products needs.
func (a *App) shopRegion(ctx context.Context) (string, error) {
	profile, err := callResult(a, ctx, func(c *line.Client) (*line.Profile, error) {
		return c.GetProfileContext(ctx)
	})
	if err != nil {
		return "", err
	}
	if profile == nil || profile.RegionCode == "" {
		return "", errors.New("your LINE profile has no shop region")
	}
	return profile.RegionCode, nil
}

func (a *App) fetchStickerPacks(ctx context.Context) ([]*stickerPack, error) {
	region, err := a.shopRegion(ctx)
	if err != nil {
		return nil, err
	}
	products, err := callResult(a, ctx, func(c *line.Client) ([]line.ShopProduct, error) {
		return c.GetOwnedProducts(ctx, line.StickerShop, region)
	})
	if err != nil {
		return nil, fmt.Errorf("could not list your sticker packs: %w", err)
	}
	packs := make([]*stickerPack, 0, len(products))
	for _, product := range products {
		if p, err := packFromProduct(product, time.Now()); err == nil {
			packs = append(packs, p)
		}
	}
	return packs, nil
}

// productVersion is the version of an owned pack that hasn't expired, as the
// connector's productVersion works it out.
func productVersion(product line.ShopProduct, now time.Time) (string, error) {
	expiry, err := product.ValidUntil.Int64()
	if err != nil || (expiry != -1 && expiry <= now.UnixMilli()) {
		return "", errors.New("pack has expired")
	}
	version := product.LatestVersion.String()
	if n, err := strconv.ParseUint(version, 10, 32); err != nil || n == 0 {
		return "", errors.New("invalid pack version")
	}
	return version, nil
}

// packFromProduct mirrors the connector's productVersion and productStickers.
func packFromProduct(product line.ShopProduct, now time.Time) (*stickerPack, error) {
	if !lineAssetID.MatchString(product.ID) {
		return nil, errors.New("invalid sticker pack ID")
	}
	version, err := productVersion(product, now)
	if err != nil {
		return nil, err
	}
	summary := product.ProductTypeSummary.Sticker
	if summary == nil || summary.ResourceType < 1 || summary.ResourceType > 6 {
		return nil, errors.New("unsupported sticker pack type")
	}
	p := &stickerPack{
		StickerPack: StickerPack{ID: product.ID, Name: product.Name},
		version:     version,
		option:      []string{"", "A", "S", "AS", "P", "PS"}[summary.ResourceType-1],
		hash:        summary.Hash,
		ids:         map[string]bool{},
	}
	if p.Name == "" {
		p.Name = "Stickers"
	}
	p.Animated = strings.ContainsAny(p.option, "AP")
	for _, r := range summary.Ranges {
		start, err := strconv.ParseUint(r.Start.String(), 10, 63)
		if err != nil || start == 0 || r.Size < 0 || r.Size > maxStickersPerPack-len(p.Stickers) {
			return nil, errors.New("invalid sticker range")
		}
		for i := range r.Size {
			id := strconv.FormatUint(start+uint64(i), 10)
			p.Stickers = append(p.Stickers, id)
			p.ids[id] = true
		}
	}
	if len(p.Stickers) == 0 {
		return nil, errors.New("sticker pack is empty")
	}
	return p, nil
}

// findSticker returns the owned pack that has the sticker, refreshing the
// list once if it isn't there (a pack bought a minute ago).
func (a *App) findSticker(ctx context.Context, packID, stickerID string) (*stickerPack, error) {
	for _, refresh := range []bool{false, true} {
		packs, err := a.ownedStickerPacks(ctx, refresh)
		if err != nil {
			return nil, err
		}
		for _, p := range packs {
			if p.ID == packID && p.ids[stickerID] {
				return p, nil
			}
		}
	}
	return nil, errors.New("that sticker isn't in your sticker packs")
}

// stickerMetadata is the content metadata of a sticker message.
func (p *stickerPack) metadata(stickerID string) map[string]string {
	md := map[string]string{
		"STKPKGID": p.ID,
		"STKID":    stickerID,
		"STKVER":   p.version,
		"STKTXT":   "[Sticker]",
	}
	if p.option != "" {
		md["STKOPT"] = p.option
	}
	if p.hash != "" {
		md["STKHASH"] = p.hash
	}
	return md
}

// StickerImage returns the still picture of an owned sticker, for the picker.
func (a *App) StickerImage(ctx context.Context, packID, stickerID string) ([]byte, string, error) {
	if !lineAssetID.MatchString(packID) || !lineAssetID.MatchString(stickerID) {
		return nil, "", ErrUnknownMedia
	}
	key := "stk/" + packID + "/" + stickerID
	if c, ok := a.media.cached(key); ok {
		return c.data, c.mime, nil
	}
	p, err := a.findSticker(ctx, packID, stickerID)
	if err != nil {
		return nil, "", ErrUnknownMedia
	}
	base := "https://stickershop.line-scdn.net/stickershop/v1/sticker/" + stickerID + "/android"
	if p.hash != "" {
		base = "https://stickershop.line-scdn.net/stickershop/v2/sticker/" + stickerID + "/" + url.PathEscape(p.hash) + "/android"
	}
	data, mime, err := a.fetchImage(ctx, base+"/sticker.png")
	if err != nil {
		return nil, "", fmt.Errorf("download sticker: %w", err)
	}
	a.media.store(key, cachedMedia{data: data, mime: mime})
	return data, mime, nil
}

// SendSticker sends a sticker from one of the user's packs. Stickers are
// sent as metadata only, never encrypted, as the connector does.
func (a *App) SendSticker(ctx context.Context, chatID, packID, stickerID, replyTo string) (*Message, error) {
	if !lineAssetID.MatchString(packID) || !lineAssetID.MatchString(stickerID) {
		return nil, errors.New("invalid sticker")
	}
	if replyTo != "" && !validMessageID(replyTo) {
		return nil, errors.New("invalid reply target")
	}
	p, err := a.findSticker(ctx, packID, stickerID)
	if err != nil {
		return nil, err
	}
	return a.sendStickerMetadata(ctx, chatID, p.metadata(stickerID), replyTo)
}

// sendStickerMetadata sends a sticker message with the given STK* metadata.
func (a *App) sendStickerMetadata(ctx context.Context, chatID string, md map[string]string, replyTo string) (*Message, error) {
	self := a.selfMid()
	if self == "" {
		return nil, errNotLoggedIn
	}
	a.mu.Lock()
	known := a.chats[chatID] != nil
	a.mu.Unlock()
	if !known {
		return nil, errUnknownChat
	}
	o := &outgoing{chatID: chatID, self: self, group: isGroupMID(chatID), plain: true}
	now := time.Now().UnixMilli()
	msg := o.newMessage(contentSticker, now)
	msg.ContentMetadata = maps.Clone(md)
	if replyTo != "" {
		msg.RelatedMessageID = replyTo
		msg.MessageRelationType = messageRelationReply
		msg.RelatedMessageServiceCode = 1
	}
	sent, err := a.deliver(ctx, o, msg, nil)
	if err != nil && replyTo != "" && line.IsTalkExceptionNotFound(err) {
		msg.RelatedMessageID, msg.MessageRelationType, msg.RelatedMessageServiceCode = "", 0, 0
		replyTo = ""
		sent, err = a.deliver(ctx, o, msg, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("send failed: %w", err)
	}
	m := sentMessage(o, msg, sent, now)
	m.Text, m.Placeholder = "[Sticker]", true
	m.ReplyTo = replyTo
	shown := *msg
	shown.ID = m.ID
	m.Media = a.mediaInfoFor(&shown, "")
	a.recordSent(m)
	return &m, nil
}
