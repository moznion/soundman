package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/soundman/config"
	"github.com/moznion/soundman/pipeline"
)

// socketDir returns a short directory: Unix socket paths are limited to ~104 bytes on macOS.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startController(t *testing.T) (socket, cfgPath string, p *pipeline.Pipeline) {
	t.Helper()
	dir := socketDir(t)
	cfgPath = filepath.Join(dir, "cfg.yaml")
	writeFile(t, cfgPath, "chain:\n  - type: gain\n    db: -6\n")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := cfg.BuildChain()
	if err != nil {
		t.Fatal(err)
	}
	p, err = pipeline.New(chain, pipeline.Options{Channels: 2, SampleRate: 48000, CapacityFrames: 4800, CrossfadeFrames: 1440})
	if err != nil {
		t.Fatal(err)
	}
	socket = filepath.Join(dir, "s.sock")
	l, err := listenControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go serveControl(ctx, l, &controller{configPath: cfgPath, stream: cfg, p: p})
	return socket, cfgPath, p
}

func mustSend(t *testing.T, socket, cmd string) string {
	t.Helper()
	status, err := sendControl(socket, cmd)
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return status
}

func TestControlCommands(t *testing.T) {
	socket, cfgPath, p := startController(t)

	for _, step := range []struct{ cmd, state string }{
		{"status", "enabled"},
		{"toggle", "bypassed"},
		{"disable", "bypassed"},
		{"enable", "enabled"},
		{"toggle", "bypassed"},
		{"toggle", "enabled"},
	} {
		status := mustSend(t, socket, step.cmd)
		if !strings.HasPrefix(status, "state="+step.state+" ") {
			t.Errorf("%s: status %q, want state=%s", step.cmd, status, step.state)
		}
		if p.Bypassed() != (step.state == "bypassed") {
			t.Errorf("%s: pipeline bypass = %v", step.cmd, p.Bypassed())
		}
	}

	status := mustSend(t, socket, "status")
	for _, c := range backendStats() {
		if !strings.Contains(status, " "+c.name+"=") {
			t.Errorf("status %q lacks %s", status, c.name)
		}
	}

	writeFile(t, cfgPath, "chain:\n  - type: gain\n    db: -3\n")
	mustSend(t, socket, "reload")

	writeFile(t, cfgPath, "chain:\n  - type: gian\n")
	if _, err := sendControl(socket, "reload"); err == nil || !strings.Contains(err.Error(), "unknown processor type") {
		t.Errorf("bad reload: got %v", err)
	}
	if _, err := sendControl(socket, "explode"); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("unknown command: got %v", err)
	}
}

func TestControlRejectsSecondInstance(t *testing.T) {
	socket, _, _ := startController(t)
	if _, err := listenControl(socket); err == nil || !strings.Contains(err.Error(), "another soundman instance") {
		t.Errorf("got %v", err)
	}
}

func TestControlReplacesStaleSocket(t *testing.T) {
	socket := filepath.Join(socketDir(t), "s.sock")
	// Simulate a crash: the socket file stays behind with nobody listening.
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	if _, err := os.Stat(socket); err != nil {
		t.Fatal(err)
	}

	l, err = listenControl(socket)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	_ = l.Close()
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Errorf("socket not removed on close: %v", err)
	}
}

func TestControlKeepsNonSocketFiles(t *testing.T) {
	path := filepath.Join(socketDir(t), "config.yaml")
	writeFile(t, path, "precious")
	if _, err := listenControl(path); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("got %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "precious" {
		t.Errorf("file changed: %q, %v", b, err)
	}
}

func TestControlRejectsSharedDirectory(t *testing.T) {
	dir := socketDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := listenControl(filepath.Join(dir, "s.sock")); err == nil || !strings.Contains(err.Error(), "writable by other users") {
		t.Errorf("got %v", err)
	}
}

func TestControlCreatesPrivateDirectory(t *testing.T) {
	dir := filepath.Join(socketDir(t), "sub")
	l, err := listenControl(filepath.Join(dir, "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // test cleanup
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("directory permissions %o, want 700", perm)
	}
}

func TestControlReleasesLockOnClose(t *testing.T) {
	socket := filepath.Join(socketDir(t), "s.sock")
	l, err := listenControl(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Errorf("socket not removed on close: %v", err)
	}
	l, err = listenControl(socket)
	if err != nil {
		t.Fatalf("restart after close: %v", err)
	}
	_ = l.Close()
}

func TestControlRejectsLongCommand(t *testing.T) {
	socket, _, _ := startController(t)
	if _, err := sendControl(socket, strings.Repeat("x", 200)); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("got %v", err)
	}
}

func TestControlCommandRejectsExtraArguments(t *testing.T) {
	if err := controlCommand("status", []string{"other.sock"}); err == nil || !strings.Contains(err.Error(), "unexpected arguments") {
		t.Errorf("got %v", err)
	}
}

func TestControlSocketPermissions(t *testing.T) {
	socket, _, _ := startController(t)
	info, err := os.Stat(socket)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("socket permissions %o, want 600", perm)
	}
}

func TestControlNotRunning(t *testing.T) {
	_, err := sendControl(filepath.Join(socketDir(t), "none.sock"), "status")
	if err == nil || !strings.Contains(err.Error(), "is it running") {
		t.Errorf("got %v", err)
	}
}
