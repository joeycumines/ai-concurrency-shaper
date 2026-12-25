package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

// ptyStep is one scripted interaction step.
type ptyStep struct {
	Send        string `json:"send"`
	Expect      string `json:"expect"`
	Timeout     string `json:"timeout"`
	CtrlC       bool   `json:"ctrlc"`
	SimWaitHeld string `json:"simWaitHeld"`
	SimRelease  string `json:"simRelease"`
	Sleep       string `json:"sleep"`
}

type ptyScript struct {
	Steps []ptyStep `json:"steps"`
}

// captured is the growing PTY transcript.
type captured struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captured) Write(p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf.Write(p)
}

func (c *captured) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// Len reports the transcript length.
func (c *captured) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Len()
}

// waitFor polls the transcript from the given offset until the pattern matches
// or the deadline hits, returning the end offset of the match. Searching from
// the offset means an expect after a send can never match older output.
func (c *captured) waitFor(pattern *regexp.Regexp, from int, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	for {
		c.mu.Lock()
		text := c.buf.String()
		c.mu.Unlock()
		if from > len(text) {
			from = len(text)
		}
		if loc := pattern.FindStringIndex(text[from:]); loc != nil {
			return from + loc[1], nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("timed out after %s waiting for %q", timeout, pattern.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// runPTY implements the `pty` subcommand: drive an interactive SSH session
// attached to a real local PTY.
func runPTY(args []string) error {
	fs := newFlagSet("pty")
	target := fs.String("target", "", "agent container service name")
	command := fs.String("cmd", "", "command to run in the PTY session (default: the agent login shell)")
	scriptPath := fs.String("script", "", "JSON step script")
	controlURL := fs.String("control", "", "simulator control base URL (default http://upstream:18081)")
	globalTimeout := fs.Duration("timeout", 180*time.Second, "overall script timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" || *scriptPath == "" {
		return fmt.Errorf("-target and -script are required")
	}
	raw, err := os.ReadFile(*scriptPath)
	if err != nil {
		return err
	}
	var script ptyScript
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&script); err != nil {
		return fmt.Errorf("parse script: %w", err)
	}
	for i, step := range script.Steps {
		actions := 0
		for _, present := range []bool{step.Send != "", step.Expect != "", step.CtrlC, step.SimWaitHeld != "", step.SimRelease != "", step.Sleep != ""} {
			if present {
				actions++
			}
		}
		if actions != 1 {
			return fmt.Errorf("step %d: exactly one action is required, got %d", i+1, actions)
		}
	}

	sshCommand, err := sshArgs(true, *target, *command)
	if err != nil {
		return err
	}
	cmd := exec.Command("ssh", sshCommand...)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 160})
	if err != nil {
		return fmt.Errorf("start PTY: %w", err)
	}
	waited := false
	defer func() {
		_ = ptmx.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			if !waited {
				_, _ = cmd.Process.Wait()
			}
		}
	}()

	transcript := &captured{}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				transcript.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	base := simBase(*controlURL)
	deadline := time.Now().Add(*globalTimeout)
	stepTimings := make([]map[string]any, 0, len(script.Steps))
	// A failed step still reports the captured transcript: the evidence is
	// the point of the run.
	reported := false
	defer func() {
		if reported {
			return
		}
		writeJSON(os.Stdout, map[string]any{
			"transcript": stripANSI(transcript.String()),
			"steps":      stepTimings,
		})
	}()
	// expectFrom advances past every send and every matched expect, so a later
	// expect observes only new output.
	expectFrom := 0
	for i, step := range script.Steps {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("script timed out before step %d", i+1)
		}
		started := time.Now()
		switch {
		case step.Send != "":
			if _, err := ptmx.Write([]byte(step.Send)); err != nil {
				return fmt.Errorf("step %d send: %w", i+1, err)
			}
			expectFrom = transcript.Len()
		case step.CtrlC:
			if _, err := ptmx.Write([]byte{0x03}); err != nil {
				return fmt.Errorf("step %d ctrl-c: %w", i+1, err)
			}
			expectFrom = transcript.Len()
		case step.Expect != "":
			pattern, err := regexp.Compile(step.Expect)
			if err != nil {
				return fmt.Errorf("step %d expect: %w", i+1, err)
			}
			timeout := 90 * time.Second
			if step.Timeout != "" {
				if timeout, err = time.ParseDuration(step.Timeout); err != nil {
					return fmt.Errorf("step %d timeout: %w", i+1, err)
				}
			}
			// The script's own deadline bounds every step wait.
			if remaining < timeout {
				timeout = remaining
			}
			end, err := transcript.waitFor(pattern, expectFrom, timeout)
			if err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
			expectFrom = end
		case step.SimWaitHeld != "":
			timeout := 30 * time.Second
			if step.Timeout != "" {
				if timeout, err = time.ParseDuration(step.Timeout); err != nil {
					return fmt.Errorf("step %d timeout: %w", i+1, err)
				}
			}
			if remaining < timeout {
				timeout = remaining
			}
			if err := simWaitHeld(base, step.SimWaitHeld, timeout); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
		case step.SimRelease != "":
			if err := simPost(base, "/control/release?profile="+step.SimRelease); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
		case step.Sleep != "":
			duration, err := time.ParseDuration(step.Sleep)
			if err != nil {
				return fmt.Errorf("step %d sleep: %w", i+1, err)
			}
			if remaining < duration {
				duration = remaining
			}
			time.Sleep(duration)
		}
		stepTimings = append(stepTimings, map[string]any{"step": i + 1, "durationMs": time.Since(started).Milliseconds()})
	}

	// Let the scripted exit sequence finish, then stop the session. Exactly
	// one Wait runs on the command: the deferred cleanup waits only when
	// this tail did not.
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	waited = true

	writeJSON(os.Stdout, map[string]any{
		"transcript": stripANSI(transcript.String()),
		"steps":      stepTimings,
	})
	reported = true
	return nil
}

// stripANSI removes terminal escape sequences from captured PTY output.
func stripANSI(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != 0x1b {
			out.WriteByte(c)
			continue
		}
		if i+1 >= len(s) {
			break
		}
		switch s[i+1] {
		case '[': // CSI ... final byte @-~
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			i = j
		case ']': // OSC ... BEL or ST
			j := i + 2
			for j < len(s) && s[j] != 0x07 {
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j++
					break
				}
				j++
			}
			i = j
		default:
			i++
		}
	}
	return out.String()
}
