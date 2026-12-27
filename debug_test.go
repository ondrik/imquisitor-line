package main

import "testing"

func TestGatewayOK(t *testing.T) {
	for _, c := range []struct {
		status int
		text   string
		want   bool
	}{
		{200, `{"code":0,"message":"OK","data":{}}`, true},
		{200, `{"code":0,"result":{"feed":{"post":{}}}}`, true},
		{200, `{"code":0,"result":null}`, false},
		{200, `{"code":500,"message":"temporary error"}`, false},
		{200, `{"code":10001,"message":"REQUEST_NOT_FOUND"}`, false},
		{404, `{"code":0,"result":{}}`, false},
		{200, `not json`, false},
	} {
		if got := gatewayOK(c.status, c.text); got != c.want {
			t.Errorf("gatewayOK(%d, %s) = %v, want %v", c.status, c.text, got, c.want)
		}
	}
}
