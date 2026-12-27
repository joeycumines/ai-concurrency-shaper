// Copyright (C) 2026 Joseph Cumines
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// defaultHangup makes a child start with the default SIGHUP action whatever the
// test process inherited (nohup leaves it ignored): a caught signal is reset on
// exec, while an ignored one stays ignored.
func defaultHangup(t *testing.T) {
	t.Helper()
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(caught) })
}

// writeEnvelopeKey writes one valid envelope key file.
func writeEnvelopeKey(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "envelope.key")
	if err := os.WriteFile(path, []byte("abcdefghijklmnopqrstuvwxyz0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// endedByHangup reports whether err is a process ended by SIGHUP.
func endedByHangup(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGHUP
}

// TestHangupEndsProxyWithoutReloadableKeys proves a hangup still ends a proxy
// that has no key source to reload, so closing its terminal never leaves it
// running with the port bound.
func TestHangupEndsProxyWithoutReloadableKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in short mode")
	}
	defaultHangup(t)
	sub, out := startProxyCmd(t, "-bind", "127.0.0.1:0", "-upstream", "http://127.0.0.1:1", "-transcode-responses-messages")
	sub.waitForListeningAddr(t, out)
	if err := sub.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the proxy survived a hangup:\n%s", out.String())
	}
	if !endedByHangup(sub.waitErr) {
		t.Fatalf("exit = %v, want the default hangup action", sub.waitErr)
	}
}

// TestHangupReloadsKeyFile proves a hangup reloads a file: key and the proxy
// keeps running.
func TestHangupReloadsKeyFile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in short mode")
	}
	defaultHangup(t)
	sub, out := startProxyCmd(t, "-bind", "127.0.0.1:0", "-upstream", "http://127.0.0.1:1",
		"-transcode-responses-messages", "-transcode-envelope-key", "file:"+writeEnvelopeKey(t))
	sub.waitForListeningAddr(t, out)
	// The listener is announced just before the signal is caught.
	time.Sleep(500 * time.Millisecond)
	if err := sub.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "envelope keyring reloaded") {
		select {
		case <-sub.done:
			t.Fatalf("the hangup ended the proxy: %v\n%s", sub.waitErr, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hangup did not reload the keyring:\n%s", out.String())
		}
	}
}

// TestBlockedKeyReadDoesNotDelayShutdown proves the proxy still shuts down
// while a reload is stuck opening a key source.
func TestBlockedKeyReadDoesNotDelayShutdown(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in short mode")
	}
	path := filepath.Join(t.TempDir(), "envelope.fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() { written <- os.WriteFile(path, []byte("abcdefghijklmnopqrstuvwxyz0123456789\n"), 0) }()
	sub, out := startProxyCmd(t, "-bind", "127.0.0.1:0", "-upstream", "http://127.0.0.1:1",
		"-transcode-responses-messages", "-transcode-envelope-key", "file:"+path,
		"-transcode-envelope-key-reload-interval", "1s")
	sub.waitForListeningAddr(t, out)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	// Nothing writes the FIFO again, so the first interval blocks in its open.
	time.Sleep(2 * time.Second)
	if err := sub.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := sub.wait(t, 10*time.Second); err != nil {
		t.Fatalf("shutdown during a blocked reload: %v\n%s", err, out.String())
	}
}

// TestClosedTerminalEndsDashboard proves closing the dashboard's terminal ends
// the proxy even when it has a key file a hangup could reload.
func TestClosedTerminalEndsDashboard(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess test in short mode")
	}
	defaultHangup(t)
	bin := filepath.Join(t.TempDir(), "test-shaper")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "-tui", "-bind", "127.0.0.1:0", "-upstream", "http://127.0.0.1:1",
		"-transcode-responses-messages", "-transcode-envelope-key", "file:"+writeEnvelopeKey(t))
	cmd.Env = append(os.Environ(), "TERM=xterm-256color")
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait() // the exit is what matters, not its status
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	// The first output is the dashboard taking over the terminal.
	drawn := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		if _, err := terminal.Read(make([]byte, 1)); err != nil {
			return
		}
		close(drawn)
		_, _ = io.Copy(io.Discard, terminal) // ends when the terminal closes
	}()
	select {
	case <-drawn:
	case <-exited:
		t.Fatal("the proxy exited before drawing the dashboard")
	case <-time.After(10 * time.Second):
		t.Fatal("the dashboard never drew")
	}
	time.Sleep(500 * time.Millisecond)
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}
	<-drained
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the proxy outlived its terminal")
	}
}
