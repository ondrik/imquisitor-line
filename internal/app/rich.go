package app

import (
	"encoding/json"
	"strings"

	"github.com/beeper/line/pkg/line"
)

// LocationInfo is a shared location.
type LocationInfo struct {
	Title   string  `json:"title,omitempty"`
	Address string  `json:"address,omitempty"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
}

// ContactCard is a shared LINE contact.
type ContactCard struct {
	MID  string `json:"mid,omitempty"`
	Name string `json:"name"`
}

// PostInfo is a note, album or other post in a group.
type PostInfo struct {
	Kind  string `json:"kind"` // "note", "album" or "post"
	Title string `json:"title,omitempty"`
	Text  string `json:"text,omitempty"`
	// Cut is true when Text is only the start of the post: LINE sends at
	// most linePostPreviewLen characters of it.
	Cut bool `json:"cut,omitempty"`
	// URL opens the post in the LINE app (a https://line.me/ link).
	URL string `json:"url,omitempty"`
}

// linePostPreviewLen is how much of a post's text LINE puts in the message.
const linePostPreviewLen = 100

// InlineEmoji is a LINE emoji inside a text message: Start and End are
// UTF-16 offsets of its placeholder text, shown from /api/sticon.
type InlineEmoji struct {
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Product string `json:"product"`
	Emoji   string `json:"emoji"`
}

// sticonResource is one entry of LINE's REPLACE.sticon.resources, as the
// connector's handlers/emoji.go reads it.
type sticonResource struct {
	Start     int    `json:"S"`
	End       int    `json:"E"`
	ProductID string `json:"productId"`
	SticonID  string `json:"sticonId"`
}

type sticonReplace struct {
	Sticon struct {
		Resources []sticonResource `json:"resources"`
	} `json:"sticon"`
}

// inlineEmoji finds LINE emoji in a text message: in the decrypted body's
// REPLACE (E2EE) or in the REPLACE metadata (plain), within textLen.
func inlineEmoji(body string, md map[string]string, textLen int) []InlineEmoji {
	var all []sticonResource
	if strings.HasPrefix(body, "{") {
		var b struct {
			Replace sticonReplace `json:"REPLACE"`
		}
		if json.Unmarshal([]byte(body), &b) == nil {
			all = append(all, b.Replace.Sticon.Resources...)
		}
	}
	if raw := md["REPLACE"]; raw != "" {
		var r sticonReplace
		if json.Unmarshal([]byte(raw), &r) == nil {
			all = append(all, r.Sticon.Resources...)
		}
	}
	var out []InlineEmoji
	for _, r := range all {
		if r.Start < 0 || r.End <= r.Start || r.End > textLen ||
			!lineAssetID.MatchString(r.ProductID) || !lineAssetID.MatchString(r.SticonID) {
			continue
		}
		overlaps := false
		for _, o := range out {
			if r.Start < o.End && r.End > o.Start {
				overlaps = true
				break
			}
		}
		if !overlaps {
			out = append(out, InlineEmoji{Start: r.Start, End: r.End, Product: r.ProductID, Emoji: r.SticonID})
		}
	}
	return out
}

// locationOf returns a location message's place.
func locationOf(msg *line.Message, body string) *LocationInfo {
	loc := msg.Location
	if loc == nil && strings.HasPrefix(body, "{") {
		var p struct {
			Location *line.MessageLocation `json:"location"`
		}
		if json.Unmarshal([]byte(body), &p) == nil {
			loc = p.Location
		}
	}
	if loc == nil || (loc.Latitude == 0 && loc.Longitude == 0) ||
		loc.Latitude < -90 || loc.Latitude > 90 || loc.Longitude < -180 || loc.Longitude > 180 {
		return nil
	}
	return &LocationInfo{Title: loc.Title, Address: loc.Address, Lat: loc.Latitude, Lon: loc.Longitude}
}

// contactOf returns a shared contact (content type 13).
func contactOf(md map[string]string) *ContactCard {
	name := md["displayName"]
	if name == "" {
		name = "LINE user"
	}
	c := &ContactCard{Name: name}
	if isUserMID(md["mid"]) {
		c.MID = md["mid"]
	}
	return c
}

// postOf describes a post notification, as the connector's
// ConvertPostNotification does.
func postOf(md map[string]string) *PostInfo {
	p := &PostInfo{Kind: "post", Text: strings.TrimSpace(md["text"])}
	switch strings.ToUpper(strings.TrimSpace(md["serviceType"])) {
	case "GB":
		p.Kind = "note"
	case "AB":
		p.Kind, p.Title = "album", strings.TrimSpace(md["albumName"])
	default:
		if p.Text == "" {
			p.Text = strings.TrimSpace(md["albumName"])
		}
	}
	switch r := []rune(p.Text); {
	case len(r) > 500:
		p.Text, p.Cut = string(r[:500]), true
	case len(r) >= linePostPreviewLen:
		p.Cut = true
	}
	if u := strings.TrimSpace(md["postEndUrl"]); strings.HasPrefix(u, "https://line.me/") {
		p.URL = u
	}
	return p
}
