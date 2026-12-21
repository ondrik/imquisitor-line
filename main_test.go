package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/ondrik/imquisitor-line/internal/app"
	"github.com/ondrik/imquisitor-line/internal/store"
	"github.com/ondrik/imquisitor-line/internal/web"
)

// TestSmoke starts the real server without a LINE session and checks that
// the key exchange works and the login page with the QR placeholder renders.
func TestSmoke(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secret, err := st.Secret()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	a, err := app.New(st, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	handler := web.New(a, secret, port, zerolog.Nop())
	srv := &http.Server{Handler: handler}
	go srv.Serve(listener)
	defer srv.Close()
	defer handler.Close()

	base := "http://" + listener.Addr().String()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}

	resp, err := client.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("without key: %d", resp.StatusCode)
	}

	resp, err = client.Get(base + "/?key=" + secret)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.RawQuery != "" {
		t.Fatalf("after key exchange: %d at %s", resp.StatusCode, resp.Request.URL)
	}
	page := string(body)
	for _, want := range []string{`id="login"`, `id="qr-placeholder"`, "LINE for IMquisitor", "<title>LINE</title>"} {
		if !strings.Contains(page, want) {
			t.Errorf("login page lacks %q", want)
		}
	}

	resp, err = client.Get(base + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	var status app.Status
	err = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if status.LoggedIn || status.Title != "LINE" || status.Login.Step != app.StepIdle {
		t.Fatalf("status: %+v", status)
	}

	// No QR code before a login was started.
	resp, err = client.Get(base + "/api/login/qr.png")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("qr.png before login: %d", resp.StatusCode)
	}
}

// #65: install-agent puts -data into the LaunchAgent, which launchd runs
// from "/": a relative -data must be stored as the absolute directory the
// user meant, so the agent uses the same data (and secret) as the URL that
// install-agent printed.
func TestInstallAgentRelativeDataDir(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home) // what the user does: `cd ~ && imquisitor-line -data line-data install-agent`
	dataDir, err := resolveDataDir("line-data")
	if err != nil {
		t.Fatal(err)
	}
	args, logPath := agentArgs(defaultAddr, dataDir, true, false)
	want := filepath.Join(home, "line-data")
	if !slices.Contains(args, want) || logPath != filepath.Join(want, "imquisitor-line.log") {
		t.Fatalf("LaunchAgent args %q, log %q; want -data %s and the log in it", args, logPath, want)
	}
	if err := run("url", defaultAddr, dataDir, false, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}

	// What launchd does: run the same arguments with cwd "/".
	t.Chdir("/")
	i := slices.Index(args, "-data")
	if err := run("url", defaultAddr, args[i+1], false, zerolog.Nop()); err != nil {
		t.Fatalf("the agent can't use the data directory the user chose: %v", err)
	}
}
