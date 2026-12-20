package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Sticker suggestions for the word being typed: EXPERIMENTAL, and a
// conservative fallback.
//
// The LINE apps suggest stickers from keyword dictionaries LINE serves: the
// shop's getSuggestDictionarySetting returns, per language, SuggestResource
// {dataUrl, version} entries, and getSuggestResourcesV2 one resource per
// owned product. Their Thrift definitions are public (CHRLINE-Thrift, linejs),
// but no open-source client downloads or parses the files behind dataUrl, the
// Chrome extension this helper imitates has no suggestion code, and beeper/line
// has none either; implementing it would mean guessing an undocumented format.
//
// So this only uses keywords that a sticker pack's productInfo.meta on LINE's
// CDN gives per sticker ("text" or "keywords" in its "stickers" entries). The
// packs checked so far have none (only id, width, height), in which case there
// are no sticker suggestions and the UI stops asking. Nothing here is ever an
// error for the user: failures are logged once and give no suggestions.

// SuggestedSticker is an owned sticker matching a typed word.
type SuggestedSticker struct {
	Pack    string `json:"pack"`
	Sticker string `json:"sticker"`
}

// StickerSuggestions answers GET /api/stickers/suggest.
type StickerSuggestions struct {
	// Available says whether any owned pack has sticker keywords at all; if
	// not, asking again for other words is pointless.
	Available bool               `json:"available"`
	Stickers  []SuggestedSticker `json:"stickers"`
}

const (
	maxSuggestedStickers  = 8
	maxStickerKeywords    = 20
	maxStickerKeywordLen  = 30
	stickerMetaConcurrent = 6
)

// stickerKeywordCache keeps the keywords of packs by "pack/version" (nil: the
// pack has none, or its meta could not be read), and which problems were
// already logged.
type stickerKeywordCache struct {
	mu     sync.Mutex
	packs  map[string]map[string][]string
	logged map[string]bool
}

// logOnce reports whether key is new (and remembers it).
func (c *stickerKeywordCache) logOnce(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logged[key] {
		return false
	}
	if c.logged == nil {
		c.logged = map[string]bool{}
	}
	c.logged[key] = true
	return true
}

// foldWord is s in lower case without accents ("Díky" -> "diky").
func foldWord(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// suggestQuery folds q, or returns "" if it isn't a word of 2-30 letters.
func suggestQuery(q string) string {
	q = foldWord(strings.TrimSpace(q))
	n := 0
	for _, r := range q {
		if !unicode.IsLetter(r) {
			return ""
		}
		n++
	}
	if n < 2 || n > maxStickerKeywordLen {
		return ""
	}
	return q
}

// parseStickerKeywords reads the per-sticker keywords of a sticker pack's
// productInfo.meta: sticker ID -> folded keywords (from "keywords" and the
// words of "text"). A meta without any gives an empty map.
func parseStickerKeywords(data []byte) (map[string][]string, error) {
	var meta struct {
		Stickers []struct {
			ID       json.RawMessage `json:"id"`
			Text     string          `json:"text"`
			Keywords []string        `json:"keywords"`
		} `json:"stickers"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	if meta.Stickers == nil {
		return nil, errors.New("no stickers in the pack metadata")
	}
	out := map[string][]string{}
	for _, s := range meta.Stickers {
		id := strings.Trim(string(s.ID), `"`)
		if !lineAssetID.MatchString(id) {
			continue
		}
		var words []string
		add := func(w string) {
			w = foldWord(strings.TrimSpace(w))
			if w != "" && len([]rune(w)) <= maxStickerKeywordLen && len(words) < maxStickerKeywords && !slices.Contains(words, w) {
				words = append(words, w)
			}
		}
		for _, k := range s.Keywords {
			add(k)
		}
		for _, w := range strings.FieldsFunc(s.Text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.Is(unicode.Mn, r) }) {
			add(w)
		}
		if len(words) > 0 {
			out[id] = words
		}
	}
	return out, nil
}

// stickerKeywords returns the keywords of an owned pack, downloading its
// meta once per version.
func (a *App) stickerKeywords(ctx context.Context, p *stickerPack) map[string][]string {
	key := p.ID + "/" + p.version
	c := &a.stickerKW
	c.mu.Lock()
	kw, ok := c.packs[key]
	c.mu.Unlock()
	if ok {
		return kw
	}
	data, err := a.fetchSmallJSON(ctx, "https://stickershop.line-scdn.net/stickershop/v1/product/"+p.ID+"/android/productInfo.meta")
	if err == nil {
		kw, err = parseStickerKeywords(data)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil // not cached: the request was cancelled
		}
		if c.logOnce("meta/" + key) {
			a.log.Debug().Str("pack", p.ID).Str("error", sanitizeError(err)).Msg("Sticker suggestions: can't read the pack's metadata")
		}
		kw = nil
	}
	if len(kw) == 0 {
		kw = nil
	}
	c.mu.Lock()
	if c.packs == nil {
		c.packs = map[string]map[string][]string{}
	}
	c.packs[key] = kw
	c.mu.Unlock()
	return kw
}

// SuggestStickers lists owned stickers with a keyword matching the word q
// (an exact match first, then keywords starting with it). It never fails:
// problems are logged once and give no suggestions.
func (a *App) SuggestStickers(ctx context.Context, q string) StickerSuggestions {
	out := StickerSuggestions{Stickers: []SuggestedSticker{}}
	packs, err := a.ownedStickerPacks(ctx, false)
	if err != nil {
		if ctx.Err() == nil && a.stickerKW.logOnce("packs") {
			a.log.Info().Str("error", sanitizeError(err)).Msg("Sticker suggestions: can't list the sticker packs")
		}
		return out
	}
	keywords := make([]map[string][]string, len(packs))
	sem := make(chan struct{}, stickerMetaConcurrent)
	var wg sync.WaitGroup
	for i, p := range packs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			keywords[i] = a.stickerKeywords(ctx, p)
		}()
	}
	wg.Wait()
	for _, kw := range keywords {
		if len(kw) > 0 {
			out.Available = true
		}
	}
	if !out.Available {
		if len(packs) > 0 && a.stickerKW.logOnce("none") {
			a.log.Info().Msg("Sticker suggestions: no owned sticker pack has sticker keywords; LINE's suggestion dictionary isn't supported")
		}
		return out
	}
	query := suggestQuery(q)
	if query == "" {
		return out
	}
	var exact, prefix []SuggestedSticker
	for i, p := range packs {
		for _, id := range p.Stickers {
			words := keywords[i][id]
			switch {
			case !p.ids[id] || len(words) == 0:
			case slices.Contains(words, query):
				exact = append(exact, SuggestedSticker{p.ID, id})
			case slices.ContainsFunc(words, func(w string) bool { return strings.HasPrefix(w, query) }):
				prefix = append(prefix, SuggestedSticker{p.ID, id})
			}
		}
	}
	all := append(exact, prefix...)
	if len(all) > maxSuggestedStickers {
		all = all[:maxSuggestedStickers]
	}
	out.Stickers = append(out.Stickers, all...)
	return out
}
