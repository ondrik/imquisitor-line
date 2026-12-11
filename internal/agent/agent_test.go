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
