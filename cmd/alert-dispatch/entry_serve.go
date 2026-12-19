// entry_serve.go runs the alert program in the foreground: the resident
// sender and the loopback web together. `alert serve` is the formal mode the
// systemd unit runs with the formal defaults (/var/log/alerts), and a bare
// `alert` is the local experience that needs no sudo, writing under data/
// next to the program. Both read the same configuration directory.
//
// The web is loopback-only and login-free in every mode: a listen address
// outside the loopback is refused, never downgraded. A web that cannot
// start — a taken port — is reported and the sender keeps delivering.
// SIGINT and SIGTERM stop both cleanly.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"standeside-alert/internal/cli"
	conf "standeside-alert/internal/config"
	"standeside-alert/trigger/go/alertwriter"
)

// resident is the long-running sender the foreground runs. The resident
// module (resident.go, developed separately) provides the implementation;
// the entry only depends on Run.
type resident interface {
	Run(ctx context.Context) error
}

// newResident is the factory seam between this entry and the resident
// module. The integration wires it to the module's constructor
//
//	NewResident(store *config.Store, alertsFile string) (*Resident, error)
//
// once resident.go lands; *Resident satisfies the interface with its
// Run(ctx) error. It is nil until then, and the foreground refuses to start
// without it — loudly: a build without the sender must not sit there looking
// like a working installation.
var newResident func(store *conf.Store, alertsFile string) (resident, error)

// exePath is where the running program is, the anchor of the local mode's
// data/ directory. A variable so a test can pin the location.
var exePath = os.Executable

// foregroundMode distinguishes the two foreground variants: they share the
// runner and differ in the paths they default to.
type foregroundMode int

const (
	modeLocal foregroundMode = iota // bare alert: config/ and data/ next to the program
	modeServe                       // alert serve: the formal defaults systemd runs with
)

// foregroundOptions is one foreground run. Dir is the --config-dir flag
// ("" applies the normal directory priority); Web is the --web on|off flag
// ("" follows settings.json "web", then on). Signals, when set, is where the
// stop signal comes from (the caller then owns signal.Notify); by default
// SIGINT and SIGTERM are watched.
type foregroundOptions struct {
	mode    foregroundMode
	dir     string
	web     string
	streams cli.Streams
	signals <-chan os.Signal
}

// localCommand parses the flags of the bare foreground run and starts it.
func localCommand(args []string, s cli.Streams) int {
	o := foregroundOptions{mode: modeLocal, streams: s}
	fs := newFlagSet("alert")
	fs.StringVar(&o.dir, "config-dir", "", "")
	fs.StringVar(&o.web, "web", "", "")
	return startParsedForeground(fs, args, &o, "alert", s)
}

// serveCommand parses the flags of the formal foreground mode and starts it.
func serveCommand(args []string, s cli.Streams) int {
	o := foregroundOptions{mode: modeServe, streams: s}
	fs := newFlagSet("serve")
	fs.StringVar(&o.dir, "config-dir", "", "")
	fs.StringVar(&o.web, "web", "", "")
	return startParsedForeground(fs, args, &o, "serve", s)
}

// startParsedForeground parses args with fs and runs the foreground. An
// unknown flag or a stray argument is a usage error, never a start. The
// options are a pointer: Parse fills the fields the flag set binds.
func startParsedForeground(fs *flag.FlagSet, args []string, o *foregroundOptions, name string, s cli.Streams) int {
	if err := fs.Parse(args); err != nil {
		warn(s.Stderr, "%s: %v\n\n%s", name, err, alertUsage)
		return 2
	}
	if fs.NArg() > 0 {
		warn(s.Stderr, "%s: unexpected argument %q\n\n%s", name, fs.Arg(0), alertUsage)
		return 2
	}
	switch strings.ToLower(o.web) {
	case "", "on", "true", "1", "yes":
	case "off", "false", "0", "no":
	default:
		warn(s.Stderr, "%s: --web wants on or off, got %q\n\n%s", name, o.web, alertUsage)
		return 2
	}
	return runForeground(*o)
}

// runForeground opens the configuration, starts the web (unless it is off or
// impossible) and runs the resident sender until the stop signal. Exit 0
// after a signal, 1 when the configuration, the factory seam or the sender
// itself failed.
func runForeground(o foregroundOptions) int {
	s := withDefaults(o.streams)
	store, err := conf.Open(conf.Options{Dir: o.dir})
	if err != nil {
		// The store leaves the files exactly as they are on an invalid set.
		warn(s.Stderr, "%v\nthe files are unchanged; fix the configuration and start again", err)
		return 1
	}
	alertsFile, injected := resolveAlertsFile(store, o.mode)
	if injected {
		// The mode's default must look like the resolved value everywhere
		// downstream: the web's path display and the state file's default
		// come from Settings.Resolved, which reads the environment.
		os.Setenv("ALERTS_FILE", alertsFile)
	}
	if newResident == nil {
		warn(s.Stderr, "the resident sender is not wired into this build (newResident is nil): nothing would consume %s; refusing to start — nothing is running", alertsFile)
		return 1
	}
	res, err := newResident(store, alertsFile)
	if err != nil {
		warn(s.Stderr, "cannot start the resident sender: %v", err)
		return 1
	}

	// The alerts file exists before the first writer needs it; the local
	// mode's data/ directory may not exist yet either.
	if err := os.MkdirAll(filepath.Dir(alertsFile), 0o755); err != nil {
		warn(s.Stderr, "cannot create the alerts directory %s: %v", filepath.Dir(alertsFile), err)
	}
	ensureAlertsFile(alertsFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs, stopWatching := stopSignals(o.signals)
	defer stopWatching()
	signalled := false
	stopped := make(chan struct{})
	go func() {
		select {
		case sig := <-sigs:
			signalled = true
			fmt.Fprintf(s.Stdout, "alert: stopping (%v)\n", sig)
			cancel()
		case <-ctx.Done():
		}
		close(stopped)
	}()

	web := startForegroundWeb(store, o, s)
	printForegroundBanner(store, alertsFile, web, o, s)

	runErr := res.Run(ctx)
	cancel() // a sender that finished on its own must still release the watcher
	stopForegroundWeb(web)
	<-stopped
	if runErr != nil && !signalled {
		warn(s.Stderr, "the resident sender stopped: %v", runErr)
		return 1
	}
	return 0
}

// stopSignals is where the stop signal comes from: the injected channel when
// the caller owns signal.Notify, otherwise a watcher on SIGINT and SIGTERM.
// A variable so tests inject a channel they can send to.
var stopSignals = func(injected <-chan os.Signal) (<-chan os.Signal, func()) {
	if injected != nil {
		return injected, func() {}
	}
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return ch, func() { signal.Stop(ch) }
}

// foregroundWeb is the web the foreground started, if any.
type foregroundWeb struct {
	srv *http.Server
	url string
}

// startForegroundWeb serves the store-backed configuration page on the
// configured loopback address. A web that cannot start is a warning and a
// zero foregroundWeb: the sender keeps delivering without the page. A
// non-loopback address is refused outright — the page is login-free, so it
// must never reach beyond this machine.
func startForegroundWeb(store *conf.Store, o foregroundOptions, s cli.Streams) foregroundWeb {
	res := store.Current().Settings.Resolved(os.Getenv)
	on := res.Web
	switch strings.ToLower(o.web) {
	case "on", "true", "1", "yes":
		on = true
	case "off", "false", "0", "no":
		on = false
	}
	if !on {
		fmt.Fprintln(s.Stdout, "web: off")
		return foregroundWeb{}
	}
	listen := res.WebListen
	if !loopbackAddr(listen) {
		warn(s.Stderr, "web: %s is not a loopback address; the login-free web only ever serves this machine, so no web is started — change web_listen or unset ALERT_WEB_LISTEN", listen)
		return foregroundWeb{}
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		warn(s.Stderr, "web: cannot listen on %s (%v); the sender keeps delivering without the web — free the port or change web_listen", listen, err)
		return foregroundWeb{}
	}
	srv := &http.Server{Handler: NewConfigHandler(store)}
	go func() { _ = srv.Serve(ln) }()
	return foregroundWeb{srv: srv, url: "http://" + ln.Addr().String()}
}

// webStopGrace bounds how long in-flight requests may finish when the
// foreground stops the web after the sender.
const webStopGrace = 5 * time.Second

// stopForegroundWeb shuts the web down, giving in-flight requests the same
// grace the other modes give.
func stopForegroundWeb(w foregroundWeb) {
	if w.srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), webStopGrace)
	defer cancel()
	_ = w.srv.Shutdown(ctx)
}

// printForegroundBanner says what is running, the way install reports its
// result: the mode, the real directories and paths, and the web address.
func printForegroundBanner(store *conf.Store, alertsFile string, web foregroundWeb, o foregroundOptions, s cli.Streams) {
	mode := "serve"
	if o.mode == modeLocal {
		mode = "local"
	}
	fmt.Fprintf(s.Stdout, "alert %s (%s mode)\nconfiguration: %s\nalerts file: %s\n", version, mode, store.Dir(), alertsFile)
	if web.url != "" {
		fmt.Fprintf(s.Stdout, "web: serving %s (loopback only); press Ctrl-C to stop\n", web.url)
	}
}

// resolveAlertsFile is the alerts file this foreground run writes: an
// ALERTS_FILE in the environment wins, then settings.json, then the mode's
// default — /var/log/alerts/alerts.ndjson for the service (where install
// prepares the directory), data/ next to the program for the local
// experience. injected is true when neither the environment nor
// settings.json named one: the caller exports the mode default so every
// later Settings.Resolved — the web's path display, the state file's default
// next to it — sees the path this run actually uses.
func resolveAlertsFile(store *conf.Store, mode foregroundMode) (path string, injected bool) {
	if v := os.Getenv("ALERTS_FILE"); v != "" {
		return v, false
	}
	if s := store.Current().Settings.AlertsFile; s != nil && *s != "" {
		return *s, false
	}
	if mode == modeLocal {
		if exe, err := exePath(); err == nil {
			return filepath.Join(filepath.Dir(exe), "data", "alerts.ndjson"), true
		}
		warn(os.Stderr, "cannot locate the program for the local data directory; using %s", alertwriter.DefaultPath)
	}
	return alertwriter.DefaultPath, true
}
