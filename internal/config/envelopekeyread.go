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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// awaitEnvelopeKeys runs one key file load and returns when it finishes or ctx
// ends. Opening a FIFO without a writer, or a file on an unresponsive mount,
// can block forever and cannot be interrupted, so a load that outlives ctx is
// abandoned: it holds only its own path and result, and nothing reads that
// result.
func awaitEnvelopeKeys(ctx context.Context, path string, load func(path string) ([][]byte, error)) ([][]byte, error) {
	type result struct {
		keys [][]byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		keys, err := load(path)
		done <- result{keys, err}
	}()
	select {
	case loaded := <-done:
		return loaded.keys, loaded.err
	case <-ctx.Done():
		return nil, fmt.Errorf("read key file %s: %w", path, ctx.Err())
	}
}

// readEnvelopeKeyFile reads a file: source, bounded to maxSecretFileBytes, and
// parses it as a keyset.
func readEnvelopeKeyFile(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	defer f.Close()
	raw, err := readBoundedEnvelopeKey(f)
	if err != nil {
		return nil, fmt.Errorf("read key file %s: %w", path, err)
	}
	return parseEnvelopeKeyset(path, raw)
}

// readInitEnvelopeKeyFile reads an init-file: source that must already exist.
func readInitEnvelopeKeyFile(path string) ([][]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("open key directory: %w", err)
	}
	defer root.Close()
	return readEnvelopeKeyLeaf(root, path)
}

// readEnvelopeKeyLeaf reads and parses the init-file: at path, whose parent
// directory is root. A missing file is fs.ErrNotExist.
func readEnvelopeKeyLeaf(root *os.Root, path string) ([][]byte, error) {
	data, err := readEnvelopeLeaf(root, filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("read key file %s: %w", path, err)
	}
	warnEnvelopeKeyFileAccess(path)
	return parseEnvelopeKeyset(path, data)
}

// readEnvelopeLeaf checks the opened handle against the rooted directory entry,
// refusing symlinks and substitutions before reading key bytes. An os.Root
// follows a symlink that stays inside it even under O_NOFOLLOW, so the entry
// itself has to be inspected.
func readEnvelopeLeaf(root *os.Root, name string) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("key file is a symlink; refusing")
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("key file is not a regular file")
	}
	file, err := root.OpenFile(name, envelopeLeafOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	after, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, opened) || !os.SameFile(after, opened) {
		return nil, errors.New("key file changed during open")
	}
	return readBoundedEnvelopeKey(file)
}

func readBoundedEnvelopeKey(file io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSecretFileBytes {
		return nil, fmt.Errorf("key file exceeds the %d byte bound", maxSecretFileBytes)
	}
	return data, nil
}
