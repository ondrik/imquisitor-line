// Package agent installs the helper as a macOS LaunchAgent.
package agent

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Label is the launchd label and plist name.
const Label = "io.github.ondrik.imquisitor-line"

// PlistPath returns ~/Library/LaunchAgents/<Label>.plist.
func PlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist"), nil
}

// Plist renders the LaunchAgent definition.
func Plist(executable string, args []string, logPath string) []byte {
	var b bytes.Buffer
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, arg := range append([]string{executable}, args...) {
		b.WriteString("\t\t<string>" + esc(arg) + "</string>\n")
	}
	b.WriteString(`	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
	<key>StandardOutPath</key>
	<string>` + esc(logPath) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(logPath) + `</string>
</dict>
</plist>
`)
	return b.Bytes()
}

// StablePath maps a binary inside a Homebrew Cellar
// (<prefix>/Cellar/imquisitor-line/<version>/bin/imquisitor-line) to the
// version-independent <prefix>/opt/imquisitor-line/bin/imquisitor-line, so the
// LaunchAgent keeps working after `brew upgrade` removes the old version.
// Other paths are returned unchanged.
func StablePath(exe string, exists func(string) bool) string {
	const cellar = "/Cellar/imquisitor-line/"
	i := strings.LastIndex(exe, cellar)
	if i < 0 {
		return exe
	}
	opt := exe[:i] + "/opt/imquisitor-line/bin/" + filepath.Base(exe)
	if exists(opt) {
		return opt
	}
	return exe
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// UnderLaunchd reports whether this process was started by our LaunchAgent.
func UnderLaunchd() bool {
	return os.Getenv("XPC_SERVICE_NAME") == Label
}

// Install writes the plist and loads it with launchctl. launchd runs the
// agent from "/", so logPath must be absolute (and so must paths in args).
func Install(args []string, logPath string) (string, error) {
	if !filepath.IsAbs(logPath) {
		return "", fmt.Errorf("log path %q is not absolute", logPath)
	}
	if runtime.GOOS != "darwin" {
		return "", errors.New("LaunchAgents are only supported on macOS")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	exe = StablePath(exe, fileExists)
	path, err := PlistPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	domain := "gui/" + strconv.Itoa(os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain+"/"+Label).Run()
	if err := os.WriteFile(path, Plist(exe, args, logPath), 0o644); err != nil {
		return "", err
	}
	if out, err := exec.Command("launchctl", "bootstrap", domain, path).CombinedOutput(); err != nil {
		return path, fmt.Errorf("launchctl bootstrap: %v: %s", err, bytes.TrimSpace(out))
	}
	return path, nil
}

// Uninstall unloads the agent and removes the plist.
func Uninstall() (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("LaunchAgents are only supported on macOS")
	}
	path, err := PlistPath()
	if err != nil {
		return "", err
	}
	_ = exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+Label).Run()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return path, err
	}
	return path, nil
}
