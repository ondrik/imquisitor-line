package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/beeper/line/pkg/line"
)

// LINE emoji ("sticons") the user owns, for the composer's emoji picker, and
// sending them inside text messages. The packs come from the LINE shop and
// each pack's meta.json on LINE's CDN, as in the connector's imagepack.go
// (ownedStickerProducts, packStickers, productSticons); the metadata of a
// sent message is built as in its sticon_send.go (outgoingText).

// EmojiPack is one of the user's LINE emoji packs.
type EmojiPack struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Emoji []EmojiItem `json:"emoji"`
}

// EmojiItem is one LINE emoji of a pack. Text stands for it in the message
// text ("(alt text)", or "(emoji)"), as the connector sends it.
type EmojiItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// emojiPack is what sending an emoji of the pack needs.
type emojiPack struct {
	EmojiPack
	version  int
	animated bool
	text     map[string]string // emoji ID -> Text
}

const (
	maxEmojiPacks    = 200
	maxEmojiPerPack  = 1000
	maxEmojiAltRunes = 30
	maxEmojiMetaSize = 1 << 20
	// maxSentEmoji caps the LINE emoji of one sent message.
	maxSentEmoji = 100
)

// emojiMetaCache keeps the parsed meta.json of packs by product and version,
// so refreshing the owned list doesn't download them all again.
type emojiMetaCache struct {
	mu    sync.Mutex
	packs map[string][]EmojiItem
}

var errEmojiNotOwned = errors.New("that LINE emoji isn't in your LINE emoji packs")

// EmojiPacks lists the LINE emoji packs the user owns (cached for a while).
func (a *App) EmojiPacks(ctx context.Context) ([]EmojiPack, error) {
	packs, err := a.emoji.get(ctx, false, a.fetchEmojiPacks)
	if err != nil {
		return nil, err
	}
	out := make([]EmojiPack, len(packs))
	for i, p := range packs {
		out[i] = p.EmojiPack
	}
	return out, nil
}

func (a *App) fetchEmojiPacks(ctx context.Context) ([]*emojiPack, error) {
	region, err := a.shopRegion(ctx)
	if err != nil {
		return nil, err
	}
	products, err := callResult(a, ctx, func(c *line.Client) ([]line.ShopProduct, error) {
		return c.GetOwnedProducts(ctx, line.SticonShop, region)
	})
	if err != nil {
		return nil, fmt.Errorf("could not list your LINE emoji: %w", err)
	}
	if len(products) > maxEmojiPacks {
		products = products[:maxEmojiPacks]
	}
	// Download the packs' meta.json a few at a time.
	results := make([]*emojiPack, len(products))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	now := time.Now()
	for i, product := range products {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p, err := a.emojiPackFromProduct(ctx, product, now)
			if err != nil {
				a.log.Debug().Err(err).Msg("Skipping a LINE emoji pack")
				return
			}
			results[i] = p
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	packs := make([]*emojiPack, 0, len(results))
	for _, p := range results {
		if p != nil {
			packs = append(packs, p)
		}
	}
	return packs, nil
}

// emojiPackFromProduct mirrors the connector's packStickers for a LINE emoji
// product: it checks the product and reads the emoji from its meta.json.
func (a *App) emojiPackFromProduct(ctx context.Context, product line.ShopProduct, now time.Time) (*emojiPack, error) {
	if !lineAssetID.MatchString(product.ID) {
		return nil, errors.New("invalid LINE emoji product ID")
	}
	version, err := productVersion(product, now)
	if err != nil {
		return nil, err
	}
	summary := product.ProductTypeSummary.Sticon
	if summary == nil || (summary.ResourceType != 1 && summary.ResourceType != 2) {
		return nil, errors.New("unsupported LINE emoji resource type")
	}
	key := product.ID + "/" + version
	a.emojiMeta.mu.Lock()
	items, ok := a.emojiMeta.packs[key]
	a.emojiMeta.mu.Unlock()
	if !ok {
		meta, err := a.fetchSmallJSON(ctx, "https://stickershop.line-scdn.net/sticonshop/v1/product/"+product.ID+"/android/meta.json")
		if err != nil {
			return nil, fmt.Errorf("download LINE emoji pack: %w", err)
		}
		if items, err = parseEmojiMeta(meta); err != nil {
			return nil, err
		}
		a.emojiMeta.mu.Lock()
		if a.emojiMeta.packs == nil || len(a.emojiMeta.packs) >= 2*maxEmojiPacks {
			a.emojiMeta.packs = make(map[string][]EmojiItem)
		}
		a.emojiMeta.packs[key] = items
		a.emojiMeta.mu.Unlock()
	}
	n, _ := strconv.Atoi(version)
	p := &emojiPack{
		EmojiPack: EmojiPack{ID: product.ID, Name: product.Name, Emoji: items},
		version:   n,
		animated:  summary.ResourceType == 2,
		text:      make(map[string]string, len(items)),
	}
	if p.Name == "" {
		p.Name = "LINE emoji"
	}
	for _, it := range items {
		p.text[it.ID] = it.Text
	}
	return p, nil
}

// parseEmojiMeta reads a LINE emoji pack's meta.json, as the connector's
// productSticons does.
func parseEmojiMeta(data []byte) ([]EmojiItem, error) {
	var meta struct {
		Orders   []string          `json:"orders"`
		AltTexts map[string]string `json:"altTexts"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("invalid LINE emoji pack: %w", err)
	}
	if len(meta.Orders) == 0 || len(meta.Orders) > maxEmojiPerPack {
		return nil, errors.New("invalid LINE emoji pack size")
	}
	items := make([]EmojiItem, 0, len(meta.Orders))
	seen := make(map[string]bool, len(meta.Orders))
	for _, id := range meta.Orders {
		if !lineAssetID.MatchString(id) {
			return nil, errors.New("invalid LINE emoji ID")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		items = append(items, EmojiItem{ID: id, Text: emojiText(meta.AltTexts[id])})
	}
	return items, nil
}

// emojiText is the text that stands for a LINE emoji: "(alt)", or "(emoji)"
// when the alt text is missing or odd (too long, control characters,
// parentheses, which would make it hard to tell apart in the draft).
func emojiText(alt string) string {
	alt = strings.TrimSpace(alt)
	ok := alt != "" && len([]rune(alt)) <= maxEmojiAltRunes && !strings.ContainsAny(alt, "()")
	for _, r := range alt {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			ok = false
		}
	}
	if !ok {
		return "(emoji)"
	}
	return "(" + alt + ")"
}

// fetchSmallJSON downloads a small JSON file from LINE's CDN.
func (a *App) fetchSmallJSON(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", line.UserAgent)
	resp, err := lineOnly(a.http).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request failed with status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxEmojiMetaSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxEmojiMetaSize {
		return nil, errors.New("response too large")
	}
	return data, nil
}

// findEmoji returns the owned pack that has the emoji, refreshing the list
// once if it isn't there (a pack bought a minute ago).
func (a *App) findEmoji(ctx context.Context, product, emoji string) (*emojiPack, error) {
	for _, refresh := range []bool{false, true} {
		packs, err := a.emoji.get(ctx, refresh, a.fetchEmojiPacks)
		if err != nil {
			return nil, err
		}
		for _, p := range packs {
			if _, ok := p.text[emoji]; ok && p.ID == product {
				return p, nil
			}
		}
	}
	return nil, errEmojiNotOwned
}

// checkEmojiSpans checks the LINE emoji chosen in the UI against the text
// (offsets in UTF-16 code units, like mentions) and returns them sorted. They
// must not overlap each other or a mention, nor split a character.
func checkEmojiSpans(text string, emoji []InlineEmoji, mentions []Mention) ([]InlineEmoji, error) {
	if len(emoji) == 0 {
		return nil, nil
	}
	if len(emoji) > maxSentEmoji {
		return nil, errors.New("too many LINE emoji")
	}
	units := utf16.Encode([]rune(text))
	// A low surrogate is the second half of a character.
	boundary := func(i int) bool { return i >= len(units) || units[i] < 0xDC00 || units[i] > 0xDFFF }
	sorted := slices.Clone(emoji)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	prevEnd := 0
	for _, e := range sorted {
		if !lineAssetID.MatchString(e.Product) || !lineAssetID.MatchString(e.Emoji) ||
			e.Start < prevEnd || e.End <= e.Start || e.End > len(units) || !boundary(e.Start) || !boundary(e.End) {
			return nil, errors.New("invalid LINE emoji")
		}
		for _, m := range mentions {
			if e.Start < m.End && e.End > m.Start {
				return nil, errors.New("invalid LINE emoji")
			}
		}
		prevEnd = e.End
	}
	return sorted, nil
}

// sticonResourceOut is one entry of REPLACE.sticon.resources in a sent
// message, in the connector's format (handlers.SticonResource).
type sticonResourceOut struct {
	Start        int    `json:"S"`
	End          int    `json:"E"`
	ProductID    string `json:"productId"`
	SticonID     string `json:"sticonId"`
	Version      int    `json:"version"`
	ResourceType string `json:"resourceType"`
}

// sticonMetadata returns the REPLACE value (sticon resources) and the
// STICON_OWNERSHIP value (the packs' product IDs, each once) for the emoji
// spans of a message, as the connector's outgoingText builds them. find
// gives the owned pack of an emoji.
func sticonMetadata(spans []InlineEmoji, find func(product, emoji string) (*emojiPack, error)) (replace json.RawMessage, ownership string, err error) {
	if len(spans) == 0 {
		return nil, "", nil
	}
	resources := make([]sticonResourceOut, 0, len(spans))
	products := []string{}
	for _, s := range spans {
		p, err := find(s.Product, s.Emoji)
		if err != nil {
			return nil, "", err
		}
		r := sticonResourceOut{Start: s.Start, End: s.End, ProductID: s.Product, SticonID: s.Emoji,
			Version: p.version, ResourceType: "STATIC"}
		if p.animated {
			r.ResourceType = "ANIMATION"
		}
		resources = append(resources, r)
		if !slices.Contains(products, s.Product) {
			products = append(products, s.Product)
		}
	}
	var rep struct {
		Sticon struct {
			Resources []sticonResourceOut `json:"resources"`
		} `json:"sticon"`
	}
	rep.Sticon.Resources = resources
	if replace, err = json.Marshal(rep); err != nil {
		return nil, "", err
	}
	own, err := json.Marshal(products)
	if err != nil {
		return nil, "", err
	}
	return replace, string(own), nil
}
