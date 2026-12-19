package app

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/beeper/line/pkg/line"
)

// LINE operation types (see beeper/line pkg/connector/consts.go).
const (
	opSendMessage     = 25
	opReceiveMessage  = 26
	opSendChatChecked = 40
	opSendContent     = 43
	opUnsendLocal     = 64
	opUnsendRemote    = 65
	opChatUpdate      = 121
	opChatUpdate2     = 122
)

// LINE message content types.
const (
	contentText  = 0
	contentImage = 1
	contentVideo = 2
	contentAudio = 3
	contentHTML  = 4
	contentCall  = 6
	// messageRelationReply is LINE's messageRelationType for replies.
	messageRelationReply = 3
	contentSticker       = 7
	contentPresence      = 8
	contentContact       = 13
	contentFile          = 14
	contentLocation      = 15
	contentPost          = 16
	contentSystem        = 18
	contentFlex          = 22
)

// LINE puts this into Text of some encrypted messages.
const lineDecryptFallbackText = "[Unable to decrypt message. Open an issue on GitHub.]"

const textCouldNotDecrypt = "[Could not decrypt]"

func isOwnMessageOp(opType int) bool {
	return opType == opSendMessage || opType == opSendContent
}

func isGroupMID(mid string) bool {
	if mid == "" {
		return false
	}
	c := mid[0] | 0x20 // ASCII lower case
	return c == 'c' || c == 'r'
}

func isUserMID(mid string) bool {
	return len(mid) > 1 && (mid[0]|0x20) == 'u'
}

// toTypeFor guesses the LINE ToType (0 user, 1 room, 2 group) from a MID.
func toTypeFor(mid string) int {
	switch strings.ToLower(mid[:min(1, len(mid))]) {
	case "c":
		return 2
	case "r":
		return 1
	}
	return 0
}

func isGroupMessage(msg *line.Message) bool {
	return msg.ToType == 1 || msg.ToType == 2
}

// chatIDForMessage returns the chat a message belongs to.
func chatIDForMessage(msg *line.Message, opType int, selfMid string) string {
	if isGroupMessage(msg) || isOwnMessageOp(opType) || (selfMid != "" && msg.From == selfMid) {
		return msg.To
	}
	return msg.From
}

func isOBSMedia(contentType int) bool {
	switch contentType {
	case contentImage, contentVideo, contentAudio, contentFile:
		return true
	}
	return false
}

func isPostNotification(msg *line.Message) bool {
	return msg.ContentType == contentPost || msg.ContentMetadata["ORGCONTP"] == "POSTNOTIFICATION"
}

// isDisplayable mirrors the connector's isBridgeableContentType: system
// messages, call events and presence are not shown.
func isDisplayable(msg *line.Message) bool {
	if msg == nil {
		return false
	}
	if isPostNotification(msg) || msg.ContentMetadata["ORGCONTP"] == "CALL" {
		return true
	}
	switch msg.ContentType {
	case contentSystem, contentCall, contentPresence:
		return false
	}
	return true
}

// replyTarget returns the ID of the message msg replies to, as the
// connector's resolveReplyRelatesTo reads it (relation type 3 is a reply).
func replyTarget(msg *line.Message) string {
	if msg.MessageRelationType != 0 && msg.MessageRelationType != messageRelationReply {
		return ""
	}
	if msg.RelatedMessageID != "" {
		return msg.RelatedMessageID
	}
	return msg.ContentMetadata["message_relation_server_message_id"]
}

// validMessageID accepts LINE server message IDs (digits only), so local
// placeholders like "local-…" are never sent as reply targets.
func validMessageID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// callInfo describes a call event (ORGCONTP "CALL"), as the connector's
// handlers/call.go reads it: TYPE "V" is a video call, DURATION is in ms.
func callInfo(md map[string]string, fromMe bool) (*CallInfo, string) {
	info := &CallInfo{Video: md["TYPE"] == "V"}
	kind := "voice call"
	if info.Video {
		kind = "video call"
	}
	if ms, err := strconv.Atoi(md["DURATION"]); err == nil && ms >= 1000 {
		info.Seconds = ms / 1000
	}
	switch {
	case info.Seconds > 0:
		return info, strings.ToUpper(kind[:1]) + kind[1:] + " · " + callDuration(info.Seconds)
	case fromMe:
		return info, "Unanswered " + kind
	default:
		return info, "Missed " + kind
	}
}

// callDuration formats seconds as m:ss or h:mm:ss.
func callDuration(s int) string {
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// needsDecryption reports whether the text of a message is worth decrypting.
// Pictures, videos and files carry their media key in the encrypted payload.
func needsDecryption(msg *line.Message) bool {
	switch msg.ContentType {
	case contentText, contentLocation, contentImage, contentVideo, contentFile:
	default:
		return false
	}
	return len(msg.Chunks) > 0 &&
		(msg.Text == "" || strings.TrimSpace(msg.Text) == lineDecryptFallbackText)
}

// messageText turns a LINE message and its decrypted body into the text shown
// in the UI. placeholder is true when the text describes unsupported content.
func messageText(msg *line.Message, body string, decryptFailed bool) (text string, placeholder bool) {
	md := msg.ContentMetadata
	if isPostNotification(msg) {
		return "[Post]", true
	}
	if md["ORGCONTP"] == "CALL" {
		return "[Call]", true
	}
	switch msg.ContentType {
	case contentText:
		if decryptFailed {
			return textCouldNotDecrypt, true
		}
		return unwrapText(body), false
	case contentImage:
		return "[Image]", true
	case contentVideo:
		return "[Video]", true
	case contentAudio:
		return "[Voice message]", true
	case contentSticker:
		return "[Sticker]", true
	case contentContact:
		if name := md["displayName"]; name != "" {
			return "[Contact: " + name + "]", true
		}
		return "[Contact]", true
	case contentFile:
		if name := md["FILE_NAME"]; name != "" {
			return "[File: " + name + "]", true
		}
		return "[File]", true
	case contentLocation:
		title := ""
		if msg.Location != nil {
			title = msg.Location.Title
		}
		if title == "" && body != "" {
			var payload struct {
				Location *line.MessageLocation `json:"location"`
			}
			if json.Unmarshal([]byte(body), &payload) == nil && payload.Location != nil {
				title = payload.Location.Title
			}
		}
		if title != "" {
			return "[Location: " + title + "]", true
		}
		return "[Location]", true
	case contentFlex, contentHTML:
		if alt := md["ALT_TEXT"]; alt != "" {
			return "[" + alt + "]", true
		}
		return "[Rich message]", true
	}
	return "[Unsupported message]", true
}

// unwrapText extracts "text" from an E2EE JSON payload like {"text":"hi"}.
func unwrapText(body string) string {
	if !strings.HasPrefix(body, "{") {
		return body
	}
	var wrapper map[string]any
	if err := json.Unmarshal([]byte(body), &wrapper); err == nil {
		if t, ok := wrapper["text"].(string); ok {
			return t
		}
	}
	return body
}
