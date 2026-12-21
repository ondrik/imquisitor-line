package suggestdump

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCompactRoundTrip(t *testing.T) {
	args := Struct{{1, I32(-7)}, {2, Str("héllo")}, {20, I64(1 << 40)}, {21, StrList{"a", "b"}}, {22, Struct{{3, StrList(make([]string, 16))}}}}
	b := EncodeCall("getX", 300, args)
	rep, err := DecodeMessage(b)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Method != "getX" || rep.Type != "call" || rep.Seq != 300 {
		t.Fatalf("header: %+v", rep)
	}
	got, _ := json.Marshal(rep.Body)
	want := `{"1":-7,"2":"héllo","20":1099511627776,"21":["a","b"],"22":{"3":["","","","","","","","","","","","","","","",""]}}`
	if string(got) != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

func TestDecodeMapBoolBinary(t *testing.T) {
	// reply "m", seq 1, struct {0: struct {1: true, 2: map<i64,string>{5: "p"}, 3: binary 0xff}}
	b := []byte{0x82, msgReply<<5 | 1, 1, 1, 'm',
		0x0c, 0x00, // field type struct, explicit id zigzag(0)
		0x11,                              // field 1, bool true
		0x1b, 0x01, 0x68, 0x0a, 0x01, 'p', // field 2, map size 1, i64->binary, key zigzag(5)=10, "p"
		0x18, 0x01, 0xff, // field 3, binary 1 byte
		0x00, 0x00}
	rep, err := DecodeMessage(b)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"0": map[string]any{"1": true, "2": map[string]any{"5": "p"}, "3": "base64:/w=="}}
	if !reflect.DeepEqual(rep.Body, want) {
		t.Errorf("got %#v", rep.Body)
	}
	for _, bad := range [][]byte{nil, {0x82}, b[:len(b)-3], {0x82, 0x41, 1, 9, 'm'}} {
		if _, err := DecodeMessage(bad); err == nil {
			t.Errorf("DecodeMessage(%x) accepted", bad)
		}
	}
}

// dictionaryReply is what getSuggestDictionarySetting answers per CHRLINE's
// definitions: a list of per-language settings with resources.
func dictionaryReply(seq int32) []byte {
	res := func(u string, v int64) Struct { return Struct{{1, Str(u)}, {2, I64(v)}, {3, I64(1700000000000)}} }
	setting := Struct{{1, Str("en")}, {2, Str("default")}, {4, res("https://dl.stickershop.line.naver.jp/suggest/en/12/dict.zip", 12)},
		{6, res("/suggest/tag/en/3.zip", 3)}, {8, res("https://evil.example.com/x", 1)}}
	// A list of structs isn't in the encoder; wrap the one setting by hand.
	inner := appendStruct(nil, setting)
	b := encodeMessage(msgReply, "getSuggestDictionarySetting", seq, nil)
	b = b[:len(b)-1]             // drop the STOP of the empty result struct
	b = append(b, 0x0c, 0x00)    // field 0: struct (explicit id 0)
	b = append(b, 0x19, 0x1c)    // field 1: list of 1 struct
	b = append(b, inner...)      // the setting
	return append(b, 0x00, 0x00) // end response struct, end result struct
}

func TestRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dump")
	var calls []string
	call := func(_ context.Context, host, path string, body []byte) (int, map[string]string, []byte, error) {
		req, err := DecodeMessage(body)
		if err != nil {
			t.Fatalf("bad request: %v", err)
		}
		calls = append(calls, host+path+" "+req.Method)
		switch {
		case req.Method == "getProfile" && host == Hosts[0]:
			return 200, map[string]string{"x-lc": "403"}, encodeMessage(msgReply, "getProfile", req.Seq, Struct{{1, Struct{{1, I32(1)}, {2, Str("forbidden")}}}}), nil
		case req.Method == "getProfile":
			return 200, map[string]string{"x-lc": "200"}, encodeMessage(msgReply, "getProfile", req.Seq, Struct{{0, Struct{{20, Str("Secret Name")}}}}), nil
		case req.Method == "getSuggestDictionarySetting" && strings.HasSuffix(calls[len(calls)-1], "getSuggestDictionarySetting") && len(calls) == 3:
			return 200, nil, dictionaryReply(req.Seq), nil
		}
		return 404, nil, []byte("Not Found"), nil
	}
	var fetched []string
	fetch := func(_ context.Context, u string) ([]byte, string, error) {
		fetched = append(fetched, u)
		return []byte("PK\x03\x04rest"), "application/zip", nil
	}
	var out bytes.Buffer
	if err := Run(context.Background(), call, fetch, []string{"789", "6362"}, dir, &out); err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{
		Hosts[0] + "/S4 getProfile",
		Hosts[1] + "/S4 getProfile",
		Hosts[1] + "/TSHOP4 getSuggestDictionarySetting",
		Hosts[1] + "/TSHOP4 getSuggestDictionarySetting",
		Hosts[1] + "/TSHOP4 getSuggestResourcesV2",
		Hosts[1] + "/TSHOP4 getSuggestResourcesV2",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Errorf("calls:\n%s", strings.Join(calls, "\n"))
	}
	wantFetched := []string{"https://dl.stickershop.line.naver.jp/suggest/en/12/dict.zip", "https://stickershop.line-scdn.net/suggest/tag/en/3.zip"}
	if !reflect.DeepEqual(fetched, wantFetched) {
		t.Errorf("downloads: %v (LINE hosts only, paths on the CDN)", fetched)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "download-01.bin")); err != nil || !bytes.HasPrefix(b, []byte("PK")) {
		t.Errorf("download not saved: %v", err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "01-getSuggestDictionarySetting-request.json"))
	if err != nil || !bytes.Contains(saved, []byte("dict.zip")) {
		t.Errorf("answer not saved: %v %s", err, saved)
	}
	s := out.String()
	for _, want := range []string{
		"Login check at " + Hosts[0] + ": not accepted (HTTP 200, x-lc: 403)",
		"Login check at " + Hosts[1] + ": accepted",
		"looks like zip",
		"skipped (not a LINE server): https://evil.example.com/x",
		"not Thrift",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("summary lacks %q:\n%s", want, s)
		}
	}
	all := s
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		all += string(b)
	}
	if strings.Contains(all, "Secret Name") {
		t.Error("the profile leaked into the output")
	}
}

func TestAllowedHost(t *testing.T) {
	for u, want := range map[string]bool{
		"https://stickershop.line-scdn.net/x":    true,
		"https://dl.stickershop.line.naver.jp/x": true,
		"http://stickershop.line-scdn.net/x":     false,
		"https://line-scdn.net.evil.com/x":       false,
		"https://example.com/x":                  false,
	} {
		if allowedHost(u) != want {
			t.Errorf("allowedHost(%q) != %v", u, want)
		}
	}
}

func TestKind(t *testing.T) {
	for in, want := range map[string]string{"\x1f\x8b..": "gzip", "PK\x03\x04": "zip", "SQLite format 3\x00": "sqlite", ` {"a":1}`: "json?", "zz": "unknown"} {
		if got := Kind([]byte(in)); got != want {
			t.Errorf("Kind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAttemptsLimitProductIDs(t *testing.T) {
	ids := make([]string, 50)
	for _, a := range attempts(ids) {
		if a.method != "getSuggestResourcesV2" {
			continue
		}
		req := a.args[0].V.(Struct)
		if n := len(req[1].V.(StrList)); n != maxProductIDs {
			t.Errorf("%s: %d product IDs", a.variant, n)
		}
	}
}

func TestRunNoServerAnswers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dump")
	n := 0
	call := func(context.Context, string, string, []byte) (int, map[string]string, []byte, error) {
		n++
		return 0, nil, nil, context.DeadlineExceeded
	}
	var out bytes.Buffer
	if err := Run(context.Background(), call, nil, nil, dir, &out); err != nil {
		t.Fatal(err)
	}
	if n != len(Hosts) || !strings.Contains(out.String(), "No server answered") {
		t.Errorf("%d calls; output:\n%s", n, out.String())
	}
}
