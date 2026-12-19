package cli

import (
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// tunnel is a remote-mode web target: the web of host, listening on
// 127.0.0.1:remotePort over there, is forwarded to 127.0.0.1:port here.
type tunnel struct {
	host             string
	port, remotePort int
	sshPort          int // 0: let ssh use its own configuration (usually 22)
}

// runTunnel is the remote mode: start an ssh process that forwards
// 127.0.0.1:port to the remote web, open the browser once the local end of the
// tunnel is up, and close everything on exit. ssh inherits the streams, so
// host-key and password prompts work as they would on the command line.
func runTunnel(s Streams, x WebExtras, t tunnel) int {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(t.port))
	// The local end of the tunnel must be free: never open the browser onto a
	// service that is already listening on the port.
	if ln, err := net.Listen("tcp", addr); err != nil {
		warn(s.Stderr, "web: local port %d on 127.0.0.1 is already in use (%v); use --port to pick another one", t.port, err)
		return 1
	} else {
		ln.Close()
	}

	bin := x.SSHBinary
	if bin == "" {
		bin = "ssh"
	}
	argv := []string{bin}
	if t.sshPort > 0 {
		argv = append(argv, "-p", strconv.Itoa(t.sshPort))
	}
	argv = append(argv,
		"-N", "-T", // no remote command, no terminal
		"-o", "ExitOnForwardFailure=yes", // a dead forward must not look like a live tunnel
		"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", t.port, t.remotePort),
		t.host)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	if err := cmd.Start(); err != nil {
		warn(s.Stderr, "web: cannot start %s: %v", bin, err)
		return 1
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	sigs, stopWatching := stopSignals(x)
	defer stopWatching()

	fmt.Fprintf(s.Stdout, "web: forwarding 127.0.0.1:%d to the web of %s (127.0.0.1:%d over there)\n", t.port, t.host, t.remotePort)
	url := "http://" + addr
	for ready := false; !ready; {
		select {
		case err := <-waited:
			if err != nil {
				warn(s.Stderr, "web: %s exited before the tunnel was ready: %v", bin, err)
			} else {
				warn(s.Stderr, "web: %s exited before the tunnel was ready", bin)
			}
			return 1
		case sig := <-sigs:
			fmt.Fprintf(s.Stdout, "web: stopping (%v)\n", sig)
			stopProcess(cmd, waited)
			return 0
		case <-time.After(150 * time.Millisecond):
			// ssh binds the forwarded local port as soon as it runs; once the
			// port accepts connections and ssh is still alive, the tunnel is
			// ours and the browser can go to it.
			if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
				conn.Close()
				ready = true
			}
		}
	}
	fmt.Fprintf(s.Stdout, "web: tunnel ready; the web of %s is at %s; press Ctrl-C to close the tunnel\n", t.host, url)
	openBrowser(x, url, s.Stderr)

	select {
	case sig := <-sigs:
		fmt.Fprintf(s.Stdout, "web: closing the tunnel (%v)\n", sig)
		stopProcess(cmd, waited)
		return 0
	case err := <-waited:
		// ssh went away on its own: a clean exit is a closed connection,
		// anything else is a broken tunnel.
		if err != nil {
			warn(s.Stderr, "web: %s exited: %v", bin, err)
			return 1
		}
		fmt.Fprintf(s.Stdout, "web: %s closed the connection\n", bin)
		return 0
	}
}

// stopProcess terminates the ssh process: SIGTERM first, SIGKILL if it ignores
// that for stopKillAfter.
func stopProcess(cmd *exec.Cmd, waited <-chan error) {
	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-waited:
	case <-time.After(stopKillAfter):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waited
	}
}
