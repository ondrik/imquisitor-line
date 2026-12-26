// Command imquisitor-line serves a local web UI for LINE that IMquisitor can
// embed as a Custom service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/ondrik/imquisitor-line/internal/agent"
	"github.com/ondrik/imquisitor-line/internal/app"
	"github.com/ondrik/imquisitor-line/internal/store"
	"github.com/ondrik/imquisitor-line/internal/web"
)

const defaultAddr = "127.0.0.1:29320"

func usage() {
	fmt.Fprintf(os.Stderr, `Usage: imquisitor-line [flags] [command]

Commands:
  serve            run the helper (default); IMquisitor can run it for you
  url              print the URL to add to IMquisitor
  install-agent    macOS: run it at login instead (LaunchAgent)
  uninstall-agent  stop the helper and remove the LaunchAgent
  debug post [link]  check whether LINE hands out the full text of a post

Flags:
`)
	flag.PrintDefaults()
}

func main() {
	addr := flag.String("addr", defaultAddr, "listen address (must be on 127.0.0.1 or localhost)")
	dataDir := flag.String("data", "", "data directory (default: platform data directory)")
	debug := flag.Bool("debug", false, "verbose logging")
	flag.Usage = usage
	flag.Parse()

	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.DateTime, NoColor: true}).
		With().Timestamp().Logger().Level(zerolog.InfoLevel)
	if *debug {
		log = log.Level(zerolog.DebugLevel)
	}

	if err := run(flag.Arg(0), *addr, *dataDir, *debug, log); err != nil {
		fmt.Fprintf(os.Stderr, "%s ERR imquisitor-line: %v\n", time.Now().Format(time.DateTime), err)
		os.Exit(1)
	}
}

func run(command, addr, dataDir string, debug bool, log zerolog.Logger) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid -addr: %w", err)
	}
	if host != "127.0.0.1" && host != "localhost" {
		return errors.New("-addr must listen on 127.0.0.1 or localhost only")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return errors.New("-addr needs an explicit port")
	}
	explicitData := dataDir != ""
	if dataDir, err = resolveDataDir(dataDir); err != nil {
		return err
	}
	st, err := store.Open(dataDir)
	if err != nil {
		return err
	}
	secret, err := st.Secret()
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/?key=%s", port, secret)

	switch command {
	case "", "serve":
		return serve(st, secret, url, port, log)
	case "url":
		fmt.Println(url)
		return nil
	case "install-agent":
		args, logPath := agentArgs(addr, dataDir, explicitData, debug)
		path, err := agent.Install(args, logPath)
		if err != nil {
			return err
		}
		fmt.Println("Installed", path)
		if waitForPort(port, 15*time.Second) {
			fmt.Println("The helper is running and will start by itself at every login.")
		} else {
			fmt.Println("The helper did not answer yet; see", logPath)
		}
		fmt.Println()
		fmt.Println("Add this URL to IMquisitor as a Custom service:")
		fmt.Println(url)
		if copyToClipboard(url) {
			fmt.Println("(copied to the clipboard)")
		}
		return nil
	case "uninstall-agent":
		path, err := agent.Uninstall()
		if err != nil {
			return err
		}
		fmt.Println("Removed", path)
		return nil
	}
	if command == "debug" {
		return debugCommand(st, flag.Arg(1), flag.Args()[min(2, flag.NArg()):])
	}
	usage()
	return fmt.Errorf("unknown command %q", command)
}

// resolveDataDir returns the data directory to use: the platform default
// when none was given, otherwise the given one made absolute, because the
// LaunchAgent gets it as an argument and launchd runs it from "/".
func resolveDataDir(dataDir string) (string, error) {
	if dataDir == "" {
		return store.DefaultDir()
	}
	return filepath.Abs(dataDir)
}

// agentArgs returns the arguments and the log path of the LaunchAgent for an
// (absolute) data directory; -data is passed only when it was given.
func agentArgs(addr, dataDir string, explicitData, debug bool) (args []string, logPath string) {
	args = []string{"-addr", addr}
	if explicitData {
		args = append(args, "-data", dataDir)
	}
	if debug {
		args = append(args, "-debug")
	}
	return args, filepath.Join(dataDir, "imquisitor-line.log")
}

func serve(st *store.Store, secret, url string, port int, log zerolog.Logger) error {
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("port %d is already in use, probably by another imquisitor-line.\n"+
			"  If it runs as a LaunchAgent, restart it instead of starting a second copy:\n"+
			"    launchctl kickstart -k gui/$(id -u)/io.github.ondrik.imquisitor-line\n"+
			"  Otherwise stop the old copy (pkill -x imquisitor-line) or use another -addr", port)
	}
	if err != nil {
		return err
	}
	a, err := app.New(st, log)
	if err != nil {
		listener.Close()
		return err
	}
	handler := web.New(a, secret, port, log)
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	log.Info().Str("data_dir", st.Dir()).Msg("Started")
	log.Info().Msg("Add this URL to IMquisitor as a Custom service: " + url)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(listener) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	// When run by IMquisitor or the LaunchAgent, exit when the binary is
	// replaced (e.g. by `brew upgrade`): they start the new version. When run by
	// IMquisitor, also exit if IMquisitor is gone.
	replaced := make(chan struct{})
	orphaned := make(chan struct{})
	byIMquisitor := os.Getenv("IMQUISITOR_HELPER") == "1"
	if byIMquisitor || agent.UnderLaunchd() {
		go watchBinary(replaced, 30*time.Second)
	}
	if byIMquisitor {
		go watchParent(orphaned, 5*time.Second)
	}
	select {
	case err = <-errc:
	case <-sig:
		log.Info().Msg("Shutting down")
	case <-replaced:
		log.Info().Msg("A new version was installed; restarting into it")
	case <-orphaned:
		log.Info().Msg("IMquisitor is gone; shutting down")
	}
	handler.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	a.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// binaryID identifies the installed binary: its resolved path (Homebrew
// installs each version in its own directory), size and modification time.
func binaryID() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	// os.Executable may already be resolved; the LaunchAgent's path (argv[0])
	// is the stable one that `brew upgrade` repoints.
	if len(os.Args) > 0 && filepath.IsAbs(os.Args[0]) {
		exe = os.Args[0]
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return ""
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d", resolved, fi.Size(), fi.ModTime().UnixNano())
}

func watchBinary(replaced chan<- struct{}, every time.Duration) {
	start := binaryID()
	if start == "" {
		return
	}
	for range time.Tick(every) {
		if now := binaryID(); now != "" && now != start {
			close(replaced)
			return
		}
	}
}

// watchParent closes orphaned when the parent process (IMquisitor) has exited
// and this process was handed to launchd.
func watchParent(orphaned chan<- struct{}, every time.Duration) {
	parent := os.Getppid()
	for range time.Tick(every) {
		if os.Getppid() != parent {
			close(orphaned)
			return
		}
	}
}

func waitForPort(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err == nil {
			c.Close()
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

func copyToClipboard(text string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run() == nil
}
