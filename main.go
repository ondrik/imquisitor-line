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
	"os/signal"
	"path/filepath"
	"strconv"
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
  serve            run the helper (default)
  url              print the URL to add to IMquisitor
  install-agent    start the helper at login (macOS LaunchAgent)
  uninstall-agent  remove the LaunchAgent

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
		fmt.Fprintln(os.Stderr, "imquisitor-line:", err)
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
	if dataDir == "" {
		if dataDir, err = store.DefaultDir(); err != nil {
			return err
		}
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
		args := []string{"-addr", addr}
		if flag.Lookup("data").Value.String() != "" {
			args = append(args, "-data", dataDir)
		}
		if debug {
			args = append(args, "-debug")
		}
		path, err := agent.Install(args, filepath.Join(dataDir, "imquisitor-line.log"))
		if err != nil {
			return err
		}
		fmt.Println("Installed and started", path)
		fmt.Println("Add this URL to IMquisitor as a Custom service:")
		fmt.Println(url)
		return nil
	case "uninstall-agent":
		path, err := agent.Uninstall()
		if err != nil {
			return err
		}
		fmt.Println("Removed", path)
		return nil
	}
	usage()
	return fmt.Errorf("unknown command %q", command)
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

	fmt.Fprintln(os.Stderr, "imquisitor-line is running. Add this URL to IMquisitor as a Custom service:")
	fmt.Fprintln(os.Stderr, "  "+url)
	log.Info().Str("data_dir", st.Dir()).Msg("Started")

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(listener) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case err = <-errc:
	case <-sig:
		log.Info().Msg("Shutting down")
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
