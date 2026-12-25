package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// runSignal implements the `signal` subcommand: send a signal to a named
// process by scanning /proc (the caller joins the target's PID namespace).
func runSignal(args []string) error {
	fs := newFlagSet("signal")
	process := fs.String("process", "", "process name (argv[0] basename or substring)")
	sigName := fs.String("sig", "HUP", "signal: HUP, TERM, or INT")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *process == "" {
		return fmt.Errorf("-process is required")
	}
	var sig syscall.Signal
	switch strings.ToUpper(*sigName) {
	case "HUP":
		sig = syscall.SIGHUP
	case "TERM":
		sig = syscall.SIGTERM
	case "INT":
		sig = syscall.SIGINT
	default:
		return fmt.Errorf("unsupported signal %q (want HUP, TERM, or INT)", *sigName)
	}

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fmt.Errorf("scan /proc: %w", err)
	}
	var signaled []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil || len(cmdline) == 0 {
			continue
		}
		argv0 := string(cmdline)
		if i := strings.IndexByte(argv0, 0); i >= 0 {
			argv0 = argv0[:i]
		}
		base := filepath.Base(argv0)
		if base != *process && !strings.Contains(argv0, *process) {
			continue
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if err := proc.Signal(sig); err == nil {
			signaled = append(signaled, pid)
		}
	}
	if len(signaled) == 0 {
		return fmt.Errorf("no process matching %q found", *process)
	}
	writeJSON(os.Stdout, map[string]any{"signaled": signaled, "signal": strings.ToUpper(*sigName)})
	return nil
}
