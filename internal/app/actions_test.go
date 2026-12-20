package app

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// LINE refuses to unsend messages older than 24 hours ("message too old",
// TalkException 71). The helper says so plainly, without calling LINE.
func TestUnsendTooOld(t *testing.T) {
	a := newReactionTestApp(t)
	old := time.Now().Add(-UnsendPeriod - time.Minute).UnixMilli()
	a.chats["c1"].messages[0].Time = old
	err := a.Unsend(context.Background(), "c1", "100")
	if !errors.Is(err, errUnsendTooOld) {
		t.Fatalf("Unsend of a 24 h old message: got %v, want %v", err, errUnsendTooOld)
	}
	if len(a.chats["c1"].messages) != 2 {
		t.Fatal("the message was removed although it wasn't unsent")
	}
}

// When LINE itself says "message too old" (e.g. the message's time isn't
// known here), the user gets the same plain message, not the raw API error.
func TestUnsendTooOldReportedByLINE(t *testing.T) {
	installFakeLINE(t, &fakeLINE{raw: map[string]func(*http.Request) *http.Response{
		"unsendMessage": func(r *http.Request) *http.Response {
			return jsonResp(r, 400, `{"code":10051,"message":"RESPONSE_ERROR","data":{"name":"TalkException","message":"TalkException","code":71,"reason":"message too old","parameterMap":{"createdTime":"1797614930285","messageUnsendPeriodMillis":"86400000"}}}`)
		},
	}})
	a := newLoggedInApp(t)
	err := a.Unsend(t.Context(), "c1", "100")
	if !errors.Is(err, errUnsendTooOld) {
		t.Fatalf("got %v, want %v", err, errUnsendTooOld)
	}
}
