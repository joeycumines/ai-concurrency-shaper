package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// sshKeyPath copies the ephemeral per-run agent key out of the shared volume
// into a private 0600 file (the volume is mounted read-only). Only a success is
// cached: a transient failure (the volume not yet populated) is retried by the
// next caller instead of becoming permanent.
var (
	sshKeyMu   sync.Mutex
	sshKeyFile string
)

func sshKeyPath() (string, error) {
	sshKeyMu.Lock()
	defer sshKeyMu.Unlock()
	if sshKeyFile != "" {
		return sshKeyFile, nil
	}
	data, err := os.ReadFile("/run/ssh-auth/id_ed25519")
	if err != nil {
		return "", fmt.Errorf("read agent SSH key: %w", err)
	}
	dir, err := os.MkdirTemp("", "harnessctl-ssh")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	sshKeyFile = path
	return sshKeyFile, nil
}

// sshArgs builds the standard non-interactive SSH invocation.
func sshArgs(tty bool, target, command string) ([]string, error) {
	key, err := sshKeyPath()
	if err != nil {
		return nil, err
	}
	args := []string{"-T"}
	if tty {
		args = []string{"-tt"}
	}
	args = append(args,
		"-i", key,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=5",
		"-o", "BatchMode=yes",
		"agent@"+target,
	)
	if command != "" {
		args = append(args, command)
	}
	return args, nil
}

// sshRun executes one headless command in an agent container.
func sshRun(target, command string, timeout time.Duration) (stdout, stderr string, err error) {
	args, err := sshArgs(false, target, command)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh", args...)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err = cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("ssh %s timed out after %s", target, timeout)
	}
	return out.String(), errOut.String(), err
}

// runSSH implements the `ssh` subcommand: one headless run, JSON result.
func runSSH(args []string) error {
	fs := newFlagSet("ssh")
	target := fs.String("target", "", "agent container service name")
	command := fs.String("cmd", "", "shell command to run")
	timeout := fs.Duration("timeout", 120*time.Second, "hard timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("-target is required")
	}
	stdout, stderr, err := sshRun(*target, *command, *timeout)
	exitCode := 0
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		exitCode = exitErr.ExitCode()
	} else if err != nil {
		exitCode = -1
		if stderr == "" {
			stderr = err.Error()
		}
	}
	writeJSON(os.Stdout, map[string]any{"exitCode": exitCode, "stdout": stdout, "stderr": stderr})
	return nil
}
