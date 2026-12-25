package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/pipeline"
)

// Control protocol: the client sends one command line; the server answers with one
// line, "ok <status>" or "error <message>", and closes the connection.
const (
	controlTimeout = 5 * time.Second
	maxCommandLen  = 64
)

var controlCommands = []string{"enable", "disable", "toggle", "reload", "status"}

// defaultSocketPath returns the per-user control socket path.
func defaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "soundman.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("soundman-%d", os.Getuid()), "soundman.sock")
}

// controller applies runtime commands, whether from the control socket or signals.
type controller struct {
	configPath string
	stream     *config.Config // stream settings fixed at startup, with the current chain
	p          *pipeline.Pipeline
	mu         sync.Mutex // serializes commands, e.g. concurrent toggles
}

func (c *controller) handle(cmd string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch cmd {
	case "enable":
		c.setBypass(false)
	case "disable":
		c.setBypass(true)
	case "toggle":
		c.setBypass(!c.p.Bypassed())
	case "reload":
		if err := c.reload(); err != nil {
			return "", err
		}
	case "status":
	default:
		return "", fmt.Errorf("unknown command %q (want one of %s)", cmd, strings.Join(controlCommands, ", "))
	}
	return c.status(), nil
}

func (c *controller) setBypass(bypass bool) {
	if c.p.Bypassed() != bypass {
		c.p.SetBypass(bypass)
		slog.Info("processing "+stateName(bypass), "bypassed", bypass)
	}
}

// reload rebuilds the chain from the configuration file. Stream settings (rate,
// channels, devices) require a restart; only the chain is replaced.
func (c *controller) reload() error {
	cfg, err := config.Load(c.configPath)
	if err != nil {
		slog.Error("reload failed; keeping current chain", "err", err)
		return err
	}
	if cfg.SampleRate != c.stream.SampleRate || cfg.Channels != c.stream.Channels {
		slog.Warn("sample_rate/channels changes require a restart; applying chain with current stream settings")
		cfg.SampleRate, cfg.Channels = c.stream.SampleRate, c.stream.Channels
	}
	chain, err := cfg.BuildChainAt(c.p.Stats().SampleRate)
	if err != nil {
		slog.Error("reload failed; keeping current chain", "err", err)
		return err
	}
	c.p.SetChain(chain)
	c.stream.Chain = cfg.Chain
	slog.Info("chain reloaded", "stages", chain.Len())
	return nil
}

// prepare sets the pipeline up for a device that runs at rate and transfers
// bufferFrames at a time. No audio may flow meanwhile.
func (c *controller) prepare(rate, bufferFrames int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	chain, err := c.stream.BuildChainAt(rate)
	if err != nil {
		return err
	}
	if err := c.p.Reconfigure(chain, pipelineOptions(c.stream, rate, bufferFrames)); err != nil {
		return err
	}
	if c.stream.SampleRate != config.RateAuto && rate != int(c.stream.SampleRate) {
		slog.Info("processing at the output device's sample rate", "rate", rate, "configured", c.stream.SampleRate)
	}
	return nil
}

func (c *controller) status() string {
	s, rt := c.p.Stats(), readRuntimeStats()
	var sb strings.Builder
	fmt.Fprintf(&sb, "state=%s buffered_ms=%.1f correction_ppm=%.1f dropped_frames=%d underruns=%d heap_kib=%d goroutines=%d",
		stateName(s.Bypassed), bufferedMs(s), s.RatioPPM, s.Dropped, s.Underruns, rt.HeapKiB, rt.Goroutines)
	for _, c := range backendStats() {
		fmt.Fprintf(&sb, " %s=%d", c.name, c.value)
	}
	return sb.String()
}

// bufferedMs returns the pipeline fill level in milliseconds.
func bufferedMs(s pipeline.Stats) float64 {
	return float64(s.Buffered) * 1000 / float64(s.SampleRate)
}

func stateName(bypassed bool) string {
	if bypassed {
		return "bypassed"
	}
	return "enabled"
}

// controlSocket is the listening control socket together with the instance lock.
// Closing it removes the socket file and releases the lock.
type controlSocket struct {
	net.Listener
	lock *os.File
}

func (s *controlSocket) Close() error {
	err := s.Listener.Close()
	return errors.Join(err, s.lock.Close())
}

// listenControl creates the control socket. An exclusive lock on "<path>.lock",
// held until Close, makes it refuse while another instance runs, so a socket file
// found without the lock was left by a crashed instance and is replaced.
func listenControl(path string) (*controlSocket, error) {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: the user-chosen socket path, in a directory checked above
	if err != nil {
		return nil, fmt.Errorf("control socket lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another soundman instance is running (control socket %s)", path)
		}
		return nil, fmt.Errorf("control socket lock: %w", err)
	}
	l, err := listenUnix(path)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return &controlSocket{Listener: l, lock: lock}, nil
}

// listenUnix listens on path, replacing a stale socket file but nothing else.
func listenUnix(path string) (net.Listener, error) {
	switch info, err := os.Lstat(path); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case info.Mode().Type() != os.ModeSocket:
		return nil, fmt.Errorf("control socket path %s exists and is not a socket", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale control socket: %w", err)
		}
	}
	// Create the socket as 0600 from the start rather than chmod-ing it afterwards.
	// The umask is process-wide, but nothing else creates files during startup.
	old := syscall.Umask(0o177)
	l, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, fmt.Errorf("control socket: %w", err)
	}
	return l, nil
}

// ensurePrivateDir creates dir as 0700 if missing and otherwise requires it to be
// owned by us and not writable by others, who could replace the socket.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !info.IsDir():
		return fmt.Errorf("control socket directory %s is not a directory", dir)
	case ok && int(st.Uid) != os.Getuid():
		return fmt.Errorf("control socket directory %s is owned by another user", dir)
	case info.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("control socket directory %s is writable by other users; choose another -socket", dir)
	}
	return nil
}

// serveControl answers commands until ctx is done.
func serveControl(ctx context.Context, l net.Listener, c *controller) {
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()
	var backoff time.Duration
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// E.g. out of file descriptors: back off instead of spinning.
			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			slog.Warn("control socket accept failed", "err", err, "retry_in_ms", backoff.Milliseconds())
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}
		backoff = 0
		go serveConn(conn, c)
	}
}

func serveConn(conn net.Conn, c *controller) {
	defer conn.Close() //nolint:errcheck // nothing to do if closing a finished connection fails
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, maxCommandLen), maxCommandLen)
	var reply string
	switch {
	case sc.Scan():
		if status, err := c.handle(strings.TrimSpace(sc.Text())); err != nil {
			reply = "error " + strings.ReplaceAll(err.Error(), "\n", " ")
		} else {
			reply = "ok " + status
		}
	case errors.Is(sc.Err(), bufio.ErrTooLong):
		reply = fmt.Sprintf("error command too long (max %d bytes)", maxCommandLen)
	case sc.Err() != nil:
		reply = "error read command: " + sc.Err().Error()
	default:
		reply = "error no command"
	}
	_, _ = fmt.Fprintln(conn, reply)
}

// sendControl sends a command to a running instance and returns its status line.
func sendControl(path, cmd string) (string, error) {
	conn, err := net.DialTimeout("unix", path, controlTimeout) //nolint:gosec // G704: a local Unix socket chosen by the user, not a network destination
	if err != nil {
		return "", fmt.Errorf("cannot reach soundman (is it running?): %w", err)
	}
	defer conn.Close() //nolint:errcheck // the reply has already been read
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	if _, err := fmt.Fprintln(conn, cmd); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read reply: %w", err)
	}
	line = strings.TrimSpace(line)
	if status, ok := strings.CutPrefix(line, "ok "); ok {
		return status, nil
	}
	return "", errors.New(strings.TrimPrefix(line, "error "))
}

// controlCommand implements `soundman enable|disable|toggle|reload|status`.
func controlCommand(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	socket := fs.String("socket", defaultSocketPath(), "control socket of the running instance")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %q (use -socket to choose an instance)", cmd, fs.Args())
	}
	status, err := sendControl(*socket, cmd)
	if err != nil {
		return err
	}
	fmt.Println(status)
	return nil
}
