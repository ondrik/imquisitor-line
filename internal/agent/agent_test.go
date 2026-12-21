package agent

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	data := Plist("/Applications/My Tools/imquisitor-line", []string{"-addr", "127.0.0.1:29320"}, "/tmp/a&b.log")
	s := string(data)
	for _, want := range []string{
		"<string>" + Label + "</string>",
		"<string>/Applications/My Tools/imquisitor-line</string>",
		"<string>127.0.0.1:29320</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>KeepAlive</key>\n\t<true/>",
		"/tmp/a&amp;b.log",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("plist lacks %q:\n%s", want, s)
		}
	}
	d := xml.NewDecoder(strings.NewReader(s))
	d.Strict = true
	for {
		if _, err := d.Token(); err != nil {
			if err.Error() != "EOF" {
				t.Fatalf("plist is not well-formed XML: %v", err)
			}
			break
		}
	}
}

func TestStablePath(t *testing.T) {
	exists := func(p string) bool { return p == "/opt/homebrew/opt/imquisitor-line/bin/imquisitor-line" }
	cases := map[string]string{
		"/opt/homebrew/Cellar/imquisitor-line/0.1.0/bin/imquisitor-line": "/opt/homebrew/opt/imquisitor-line/bin/imquisitor-line",
		"/usr/local/Cellar/imquisitor-line/0.1.0/bin/imquisitor-line":    "/usr/local/Cellar/imquisitor-line/0.1.0/bin/imquisitor-line",
		"/Users/me/bin/imquisitor-line":                                  "/Users/me/bin/imquisitor-line",
	}
	for in, want := range cases {
		if got := StablePath(in, exists); got != want {
			t.Errorf("StablePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// #65: launchd runs the agent from "/", so a relative log path would point
// elsewhere; Install refuses it (on every OS, before touching launchd).
func TestInstallRejectsRelativeLogPath(t *testing.T) {
	if _, err := Install([]string{"-data", "/abs"}, "line-data/imquisitor-line.log"); err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Errorf("Install with a relative log path: %v", err)
	}
}
