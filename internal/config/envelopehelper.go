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

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"time"
)

// envelopeHelperOutputLimit bounds a helper's retained stdout.
const envelopeHelperOutputLimit = 64 << 10

// envelopeHelperTimeout bounds one helper run when no timeout is configured.
const envelopeHelperTimeout = 30 * time.Second

// runEnvelopeHelper runs the no-shell command of an exec: source and returns
// its stdout: stdin is /dev/null, stderr is discarded, and stdout is bounded.
// An error names only the kind of failure, never the arguments or the output,
// because either may carry a credential.
func runEnvelopeHelper(parent context.Context, argument string, timeout time.Duration) ([]byte, error) {
	var argv []string
	if err := json.Unmarshal([]byte(argument), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
		return nil, errors.New(`exec: requires a JSON array of strings, e.g. exec:["/abs/cmd","arg"]`)
	}
	if timeout <= 0 {
		timeout = envelopeHelperTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.WaitDelay = time.Second
	output := &boundedHelperOutput{limit: envelopeHelperOutputLimit}
	command.Stdout = output
	err := command.Run()
	if output.buffer.Len() > envelopeHelperOutputLimit {
		return nil, fmt.Errorf("exec helper output exceeds %d bytes", envelopeHelperOutputLimit)
	}
	if err == nil {
		return output.buffer.Bytes(), nil
	}
	var exit *exec.ExitError
	switch {
	case parent.Err() != nil:
		return nil, fmt.Errorf("exec helper interrupted: %w", parent.Err())
	case ctx.Err() != nil:
		return nil, fmt.Errorf("exec helper did not finish within %s", timeout)
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return nil, fmt.Errorf("exec helper exited with status %d", exit.ExitCode())
	case errors.As(err, &exit):
		return nil, errors.New("exec helper was ended by a signal")
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("exec helper was not found")
	case errors.Is(err, fs.ErrPermission):
		return nil, errors.New("exec helper is not executable")
	case errors.Is(err, exec.ErrWaitDelay):
		return nil, errors.New("exec helper exited but left its output open")
	default:
		return nil, errors.New("exec helper could not run")
	}
}

// boundedHelperOutput retains at most one byte beyond the allowed output.
// Returning an error makes the command's stdout copier stop rather than
// retaining attacker-controlled output or waiting forever on a full pipe.
type boundedHelperOutput struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedHelperOutput) Write(value []byte) (int, error) {
	remaining := b.limit + 1 - b.buffer.Len()
	n, _ := b.buffer.Write(value[:min(len(value), remaining)])
	if n != len(value) {
		return n, errors.New("key helper output limit")
	}
	return n, nil
}
