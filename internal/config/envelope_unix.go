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

package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// envelopeLeafOpenFlags opens a key file for reading. O_NONBLOCK keeps a FIFO
// swapped in after the regular-file check from blocking the open.
const envelopeLeafOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK

// initEnvelopeKeyFile reads or creates the keyfile described by path.
func initEnvelopeKeyFile(path string) ([][]byte, error) {
	return initEnvelopeKeyFileWithLink(path, os.Link)
}

// initEnvelopeKeyFileWithLink is the platform implementation of init-file
// handling. linkFn is the publication primitive (os.Link in production, a seam
// for tests that simulate unsupported links, permission failures, and races).
//
// The parent directory is opened as an os.Root: ancestor symlinks (macOS
// /var -> /private/var, t.TempDir paths) are followed normally, but no path
// component can escape it, and only a symlink at the LEAF key path is refused.
func initEnvelopeKeyFileWithLink(path string, linkFn func(oldname, newname string) error) ([][]byte, error) {
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open key directory %s: %w", dir, err)
	}
	defer root.Close()
	name := filepath.Base(path)

	if keys, err := readEnvelopeKeyLeaf(root, path); !errors.Is(err, fs.ErrNotExist) {
		return keys, err
	}

	// Creation is serialized by an OS advisory lock on <path>.lock, so
	// concurrent starts on any filesystem converge on one complete key. A
	// process-wide mutex also serializes creation in-process: os.Root's
	// concurrent openat on one directory is not reliable on every platform.
	envelopeInitMu.Lock()
	defer envelopeInitMu.Unlock()
	release, err := lockEnvelopeKeyFile(path)
	if err != nil {
		return nil, fmt.Errorf("lock key file %s: %w", path, err)
	}
	defer release()

	// Re-check under the lock: another process may have won.
	if keys, err := readEnvelopeKeyLeaf(root, path); !errors.Is(err, fs.ErrNotExist) {
		return keys, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate a key: %w", err)
	}
	tmpName := name + ".tmp"
	_ = root.Remove(tmpName)
	tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create a temporary key file in %s: %w", dir, err)
	}
	discard := func() { _ = root.Remove(tmpName) }
	if _, err := tmp.Write(envelopeKeyFileRecord(key)); err != nil {
		tmp.Close()
		discard()
		return nil, fmt.Errorf("write key file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		discard()
		return nil, fmt.Errorf("sync key file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		discard()
		return nil, fmt.Errorf("close key file: %w", err)
	}

	tmpPath, finalPath := filepath.Join(dir, tmpName), filepath.Join(dir, name)
	if err := linkFn(tmpPath, finalPath); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// A concurrent winner published first: load its complete key.
			if data, readErr := readEnvelopeLeaf(root, name); readErr == nil && envelopeKeyFileUsable(data) {
				discard()
				return parseEnvelopeKeyset(path, data)
			}
		}
		if linkUnsupported(err) {
			// No hard links on this filesystem: the lock makes a rename safe.
			renameErr := root.Rename(tmpName, name)
			if renameErr == nil {
				if err := syncEnvelopeDir(root); err != nil {
					return nil, err
				}
				warnEnvelopeKeyFileAccess(path)
				return [][]byte{key}, nil
			}
			err = errors.Join(err, renameErr)
		}
		discard()
		return nil, fmt.Errorf("publish key file %s: %w", path, err)
	}
	discard()
	if err := syncEnvelopeDir(root); err != nil {
		return nil, err
	}
	warnEnvelopeKeyFileAccess(path)
	return [][]byte{key}, nil
}

// linkUnsupported reports a hard-link failure caused by the filesystem, not by
// a real permission denial.
func linkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, errors.ErrUnsupported)
}

// envelopeInitMu serializes init-file creation within one process.
var envelopeInitMu sync.Mutex

// lockEnvelopeKeyFile takes an exclusive advisory lock on <path>.lock.
func lockEnvelopeKeyFile(path string) (func(), error) {
	file, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		file.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}

// syncEnvelopeDir fsyncs the directory so a published name survives a crash.
func syncEnvelopeDir(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open key directory for sync: %w", err)
	}
	defer dir.Close()
	return envelopeDirSyncResult(root.Name(), dir.Sync())
}

// envelopeDirSyncResult accepts a filesystem that cannot sync a directory at
// all (some network and FUSE mounts): the key is already published there, so
// refusing it would only fail the first start. The weaker durability is logged.
// Any other failure is returned.
func envelopeDirSyncResult(dir string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.EINVAL), errors.Is(err, errors.ErrUnsupported):
		log.Printf("-transcode-envelope-key: note: the filesystem of %s cannot sync a directory; a crash before it writes back can lose a key file created just now", dir)
		return nil
	default:
		return fmt.Errorf("sync key directory: %w", err)
	}
}

// warnEnvelopeKeyFileAccess warns when a key file is readable by another user.
func warnEnvelopeKeyFileAccess(path string) {
	info, err := os.Stat(path)
	if err != nil {
		log.Printf("-transcode-envelope-key init-file:%s: cannot inspect the key file permissions: %v", path, err)
		return
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		log.Printf("-transcode-envelope-key init-file:%s: key file permissions %04o allow other users to read the key; use 0600", path, perm)
	}
}
