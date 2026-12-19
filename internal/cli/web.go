package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultWebPort = 8099
	// remoteWebPort is the port the web listens on, on the remote host.
	remoteWebPort = 8099
	// shutdownGrace bounds how long in-flight requests may finish after the
	// stop signal.
	shutdownGrace = 5 * time.Second
	// stopKillAfter bounds how long a forwarded ssh process may take to die
	// after SIGTERM before it is killed.
	stopKillAfter = 2 * time.Second
)

// Web serves the web UI on the loopback interface, or forwards the web of a
// remote host over SSH. It only ever binds 127.0.0.1; when the local port is
// already taken it reports that and exits without opening the browser.
func Web(args []string, s Streams, x WebExtras) int {
	s = s.withDefaults()
	port, remotePort, sshPort := defaultWebPort, remoteWebPort, 0
	fs := newFlagSet("web")
	fs.IntVar(&port, "port", port, "")
	fs.IntVar(&remotePort, "remote-port", remotePort, "")
	fs.IntVar(&sshPort, "ssh-port", sshPort, "")
	// flag stops at the first positional argument. Also accept web user@host --port N.
	if len(args) > 1 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprint(s.Stdout, usage)
			return 0
		}
		warn(s.Stderr, "web: %v\n\n%s", err, usage)
		return 2
	}
	if fs.NArg() > 1 {
		warn(s.Stderr, "web: expected at most one argument, the [user@host] target\n\n%s", usage)
		return 2
	}
	if !validPort(port) || !validPort(remotePort) || !validPort(sshPort) {
		warn(s.Stderr, "web: ports must be between 0 and 65535\n\n%s", usage)
		return 2
	}
	host := fs.Arg(0)
	if fs.NArg() == 1 && (host == "" || strings.HasPrefix(host, "-") || remotePort == 0) {
		warn(s.Stderr, "web: invalid SSH target or remote port")
		return 2
	}
	if host != "" {
		if port == 0 {
			warn(s.Stderr, "web: remote forwarding needs a fixed --port (0 only works in local mode)\n\n%s", usage)
			return 2
		}
		return runTunnel(s, x, tunnel{host: host, port: port, remotePort: remotePort, sshPort: sshPort})
	}
	return serveLocalWeb(s, x, port)
}

func validPort(p int) bool {
	return p >= 0 && p <= 65535
}

// stopSignals returns the channel web waits on for the stop signal, installing
// a watcher for SIGINT and SIGTERM when the caller did not provide one.
func stopSignals(x WebExtras) (c <-chan os.Signal, cleanup func()) {
	if x.Signals != nil {
		return x.Signals, func() {}
	}
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	return ch, func() { signal.Stop(ch) }
}

// serveLocalWeb is the local mode: listen on 127.0.0.1:port and serve until the
// stop signal.
func serveLocalWeb(s Streams, x WebExtras, port int) int {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		warn(s.Stderr, "web: cannot listen on %s: %v; if the port is already taken, use --port to pick another one", addr, err)
		return 1
	}
	defer ln.Close()
	srv := &http.Server{Handler: x.Handler}
	if srv.Handler == nil {
		srv.Handler = placeholderHandler()
	}
	sigs, stopWatching := stopSignals(x)
	defer stopWatching()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	url := fmt.Sprintf("http://%s", ln.Addr())
	fmt.Fprintf(s.Stdout, "web: serving %s (loopback only); press Ctrl-C to stop\n", url)
	openBrowser(x, url, s.Stderr)

	select {
	case sig := <-sigs:
		fmt.Fprintf(s.Stdout, "web: stopping (%v)\n", sig)
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = srv.Shutdown(ctx)
		return 0
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			warn(s.Stderr, "web: %v", err)
			return 1
		}
		return 0
	}
}

// placeholderHandler serves a minimal page until the web UI ships with the
// unified alert entry.
func placeholderHandler() http.Handler {
	const page = `<!doctype html>
<html lang="zh-CN">
<head><meta charset="utf-8"><title>alert web</title></head>
<body>
<h1>alert web</h1>
<p>Web 服务正在本机回环地址上运行。完整的 Web 配置界面随统一 alert 入口发布；当前版本仅提供端口转发与本机监听。</p>
</body>
</html>`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, page)
	})
}

// openBrowser opens the URL with the injected or the platform opener. A failure
// is reported but never stops web: the URL is on stdout for manual opening.
func openBrowser(x WebExtras, url string, errw io.Writer) {
	open := x.OpenBrowser
	if open == nil {
		open = defaultOpenBrowser
	}
	if err := open(url); err != nil {
		warn(errw, "web: cannot open a browser (%v); open %s yourself", err, url)
	}
}

// defaultOpenBrowser launches the platform browser without waiting for it.
func defaultOpenBrowser(url string) error {
	var bin string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		bin, args = "open", []string{url}
	case "windows":
		bin, args = "rundll32", []string{"url.dll,FileProtocolHandler", url}
	default:
		bin, args = "xdg-open", []string{url}
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Start()
}
