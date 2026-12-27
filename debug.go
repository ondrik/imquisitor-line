package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	gen "github.com/beeper/line/pkg"
	"github.com/beeper/line/pkg/line"

	"github.com/ondrik/imquisitor-line/internal/store"
)

const (
	gatewayHost = "https://line-chrome-gw.line-apps.com"
	// mainHost is LINE's main server, where other unofficial clients reach
	// the note gateway (/ext/note/nt/api/v57/); it is tried with the Chrome
	// extension's own identity.
	mainHost = "https://gw.line.naver.jp"
	notePath = "/ext/note/nt/api/v57"
	// timelineChannelID is the channel whose token the LINE Chrome extension
	// sends with /api/timeline/ requests (X-Line-ChannelToken).
	timelineChannelID = "1341209850"
)

// debugCommand runs `imquisitor-line debug <what> [args]`.
func debugCommand(st *store.Store, what string, args []string) error {
	switch what {
	case "post":
		return debugPost(st, args)
	}
	return fmt.Errorf("unknown debug command %q; have: post", what)
}

// debugPost checks whether LINE's Chrome gateway hands out the full text of
// a post (LINE puts only its first 100 characters into the chat message).
// It finds the newest post in recent chats (or uses the line.me post link
// given as an argument), checks that timeline requests are signed right with
// a call the Chrome extension makes, then tries likely ways to fetch a post.
func debugPost(st *store.Store, args []string) error {
	sess, err := st.LoadSession()
	if err != nil {
		return err
	}
	if sess == nil || !sess.LoggedIn() {
		return errors.New("not logged in: log in to LINE in the helper first")
	}
	token := sess.AccessToken
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := line.NewClient(token)
	say := func(format string, a ...any) { fmt.Println(redact(fmt.Sprintf(format, a...), token)) }

	profile, err := c.GetProfileContext(ctx)
	if err != nil {
		return fmt.Errorf("read your LINE profile (if the token expired, open the helper once and retry): %s", redact(err.Error(), token))
	}

	var postURL string
	var preview int
	if len(args) > 0 {
		postURL = args[0]
	} else {
		say("Looking for the newest post in your recent chats…")
		msg, err := findPost(ctx, c)
		if err != nil {
			return errors.New(redact(err.Error(), token))
		}
		keys := make([]string, 0, len(msg.ContentMetadata))
		for k := range msg.ContentMetadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		say("Found a post (message %s, content type %d). Its metadata keys: %s", msg.ID, msg.ContentType, strings.Join(keys, ", "))
		postURL = msg.ContentMetadata["postEndUrl"]
		preview = len([]rune(msg.ContentMetadata["text"]))
		say("Text in the message: %d characters", preview)
	}
	u, err := url.Parse(postURL)
	if err != nil || postURL == "" {
		return fmt.Errorf("no usable post link (postEndUrl %q)", postURL)
	}
	q := u.Query()
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k)
	}
	sort.Strings(names)
	say("Post link: %s%s, parameters: %s", u.Host, u.Path, strings.Join(names, ", "))
	homeID := firstOf(q, "homeId", "homeid", "chatId")
	postID := firstOf(q, "postId", "postid", "contentId")
	if homeID == "" || postID == "" {
		return errors.New("the post link has no homeId/postId; send this output anyway")
	}

	channelToken, err := c.AcquireChannelAccessToken(timelineChannelID)
	if err != nil {
		return fmt.Errorf("get the timeline channel token: %s", redact(err.Error(), token))
	}
	say("Got a timeline channel token.")
	redactAll := func(s string) string { return strings.ReplaceAll(redact(s, token), channelToken, "<channel-token>") }
	get := func(path string, params url.Values, body string) (int, string) {
		full := path
		if len(params) > 0 {
			full += "?" + params.Encode()
		}
		status, text, err := gatewayGet(ctx, token, channelToken, full, body)
		if err != nil {
			return 0, redactAll(err.Error())
		}
		return status, redactAll(text)
	}

	// A call the extension makes, to check the signing: which body string
	// the signature of a GET uses isn't known, so try both.
	control := url.Values{"targetMid": {profile.Mid}, "myMid": {profile.Mid}, "myRegion": {profile.RegionCode}}
	signBody := ""
	status, text := get("/api/timeline/getCover", control, signBody)
	say("\nControl (the extension's getCover): HTTP %d %s", status, short(text, 200))
	if !gatewayOK(status, text) {
		signBody = "undefined"
		status, text = get("/api/timeline/getCover", control, signBody)
		say("Control, signed differently: HTTP %d %s", status, short(text, 200))
		if !gatewayOK(status, text) {
			say("The control call failed, so the results below may only show that the signing is off.")
			signBody = ""
		}
	}

	getPost := url.Values{"homeId": {homeID}, "postId": {postID}, "sourceType": {"TALKROOM"}}
	listPosts := url.Values{"homeId": {homeID}, "sourceType": {"TALKROOM"}, "postLimit": {"20"}, "commentLimit": {"0"}, "likeLimit": {"0"}}
	// The 0.1.19 probe showed that the gateway has no post calls under
	// /api/timeline/ itself; these try the note gateway that other clients
	// use, through the Chrome gateway (with and without the /api/timeline/
	// prefix, as only that prefix carries the channel token) and on the main
	// server.
	tries := []struct {
		main   bool
		path   string
		params url.Values
	}{
		{false, "/api/timeline" + notePath + "/post/get.json", getPost},
		{false, notePath + "/post/get.json", getPost},
		{false, "/api/timeline" + notePath + "/post/list.json", listPosts},
		{false, notePath + "/post/list.json", listPosts},
		{true, notePath + "/post/get.json", getPost},
		{true, notePath + "/post/list.json", listPosts},
	}
	say("\nTrying to fetch the post from LINE's note service:")
	found := false
	for _, t := range tries {
		var status int
		var text string
		where := "Chrome gateway"
		if t.main {
			where = "main server"
			full := t.path + "?" + t.params.Encode()
			var err error
			if status, text, err = mainGet(ctx, token, channelToken, profile.Mid, full); err != nil {
				text = err.Error()
			}
			text = redactAll(text)
		} else {
			status, text = get(t.path, t.params, signBody)
		}
		say("  %s %s: HTTP %d %s", where, t.path, status, short(text, 300))
		if gatewayOK(status, text) {
			found = true
			if n := longestText(text); n > 0 {
				say("    longest text in the answer: %d characters (the message had %d)", n, preview)
			}
		}
	}
	if found {
		say("\nAt least one call answered OK: send this output so the helper can show the whole post.")
	} else {
		say("\nNo call returned the post.")
	}
	return nil
}

// findPost returns the newest post notification with a post link among the
// recent messages of the most recently active chats.
func findPost(ctx context.Context, c *line.Client) (*line.Message, error) {
	res, err := c.GetMessageBoxes(line.MessageBoxesOptions{ActiveOnly: true, MessageBoxCountLimit: 50, LastMessagesPerMessageBoxCount: 1})
	if err != nil {
		return nil, fmt.Errorf("list chats: %w", err)
	}
	var best *line.Message
	var bestTime int64
	for i, box := range res.MessageBoxes {
		if i >= 30 || ctx.Err() != nil {
			break
		}
		msgs, err := c.GetRecentMessagesV2(box.ID, 200)
		if err != nil {
			continue
		}
		for _, m := range msgs {
			if m == nil || (m.ContentType != 16 && m.ContentMetadata["ORGCONTP"] != "POSTNOTIFICATION") || m.ContentMetadata["postEndUrl"] == "" {
				continue
			}
			if t, _ := m.CreatedTime.Int64(); best == nil || t > bestTime {
				best, bestTime = m, t
			}
		}
	}
	if best == nil {
		return nil, errors.New("no post found in the 30 most recent chats; pass the post's line.me link as an argument")
	}
	return best, nil
}

// gatewayGet sends a GET to the Chrome gateway the way the extension's
// gateway client does: access token, channel token for /api/timeline/, and
// an X-Hmac over the path (with the query) and body.
func gatewayGet(ctx context.Context, token, channelToken, path, signBody string) (int, string, error) {
	runner, err := gen.GetRunner()
	if err != nil {
		return 0, "", fmt.Errorf("HMAC runner: %w", err)
	}
	sig, err := runner.GetSignature(path, signBody, token)
	if err != nil {
		return 0, "", fmt.Errorf("HMAC signature: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gatewayHost+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", line.UserAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Line-Chrome-Version", line.ExtensionVersion)
	req.Header.Set("X-Line-Access", token)
	req.Header.Set("X-Line-ChannelToken", channelToken)
	req.Header.Set("X-LAL", "en_US")
	req.Header.Set("X-Hmac", sig)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(data), err
}

// mainGet sends a GET to LINE's main server with the Chrome extension's
// own identity (the X-Line-Application the LINE library sends), the access
// token and the timeline channel token.
func mainGet(ctx context.Context, token, channelToken, mid, path string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mainHost+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", line.UserAgent)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Line-Application", "CHROMEOS\t"+line.ExtensionVersion+"\tChrome_OS")
	req.Header.Set("X-Line-Access", token)
	req.Header.Set("X-Line-ChannelToken", channelToken)
	req.Header.Set("X-Line-Mid", mid)
	req.Header.Set("X-LAL", "en_US")
	req.Header.Set("X-LPV", "1")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(data), err
}

// gatewayOK reports whether an answer is a success: the Chrome gateway's
// {"message":"OK",...} or the note service's {"code":0,"result":{...}}.
func gatewayOK(status int, text string) bool {
	var v struct {
		Message string          `json:"message"`
		Code    *int            `json:"code"`
		Result  json.RawMessage `json:"result"`
	}
	if status != http.StatusOK || json.Unmarshal([]byte(text), &v) != nil {
		return false
	}
	return v.Message == "OK" || (v.Code != nil && *v.Code == 0 && len(v.Result) > 0 && string(v.Result) != "null")
}

// longestText returns the length in characters of the longest string in a
// JSON answer, to see whether it holds more of a post than the message did.
func longestText(text string) int {
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return 0
	}
	best := 0
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			best = max(best, len([]rune(x)))
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	return best
}

func firstOf(q url.Values, names ...string) string {
	for _, n := range names {
		if v := q.Get(n); v != "" {
			return v
		}
	}
	return ""
}

func short(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// redact removes the access token from text that is printed.
func redact(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "<token>")
}
