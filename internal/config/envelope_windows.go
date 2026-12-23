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

//go:build windows

package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// initEnvelopeKeyFile reads or creates the keyfile described by path.
func initEnvelopeKeyFile(path string) ([][]byte, error) {
	return initEnvelopeKeyFileWithLink(path, os.Link)
}

// initEnvelopeKeyFileWithLink is the Windows platform implementation of
// init-file handling: the same rooted, locked, framed publication as Unix,
// plus an owner-only protected DACL on the created file and a read-time
// warning when an existing keyfile grants other principals access.
func initEnvelopeKeyFileWithLink(path string, linkFn func(oldname, newname string) error) ([][]byte, error) {
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open key directory %s: %w", dir, err)
	}
	defer root.Close()
	name := filepath.Base(path)

	if info, err := root.Lstat(name); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("key file %s is a symlink; refusing", path)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("inspect key file %s: %w", path, err)
	}
	if data, err := readEnvelopeLeaf(root, name); err == nil {
		warnEnvelopeKeyFileACL(path)
		return parseEnvelopeKeyset(path, data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read key file %s: %w", path, err)
	}

	envelopeInitMu.Lock()
	defer envelopeInitMu.Unlock()
	release, err := lockEnvelopeKeyFile(path)
	if err != nil {
		return nil, fmt.Errorf("lock key file %s: %w", path, err)
	}
	defer release()

	if data, err := readEnvelopeLeaf(root, name); err == nil {
		warnEnvelopeKeyFileACL(path)
		return parseEnvelopeKeyset(path, data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read key file %s: %w", path, err)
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
	if err := protectEnvelopeKeyFile(filepath.Join(dir, tmpName)); err != nil {
		tmp.Close()
		discard()
		return nil, err
	}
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
			if data, readErr := readEnvelopeLeaf(root, name); readErr == nil && envelopeKeyFileUsable(data) {
				discard()
				return parseEnvelopeKeyset(path, data)
			}
		}
		if linkUnsupported(err) {
			if renameErr := root.Rename(tmpName, name); renameErr == nil {
				warnEnvelopeKeyFileACL(path)
				return [][]byte{key}, nil
			}
		}
		discard()
		return nil, fmt.Errorf("publish key file %s: %w", path, err)
	}
	discard()
	warnEnvelopeKeyFileACL(path)
	return [][]byte{key}, nil
}

// linkUnsupported reports a hard-link failure caused by the filesystem.
func linkUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) ||
		errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) ||
		errors.Is(err, errors.ErrUnsupported)
}

// envelopeInitMu serializes init-file creation within one process.
var envelopeInitMu sync.Mutex

// lockEnvelopeKeyFile takes an exclusive lock on <path>.lock.
func lockEnvelopeKeyFile(path string) (func(), error) {
	file, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	var overlapped windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped); err != nil {
		file.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
		_ = file.Close()
	}, nil
}

// protectEnvelopeKeyFile applies an owner-only protected DACL: only the
// current user can read or write the keyfile.
func protectEnvelopeKeyFile(path string) error {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("key file ACL: current user: %w", err)
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeType:  windows.TRUSTEE_IS_SID,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}, nil)
	if err != nil {
		return fmt.Errorf("key file ACL: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil,
	); err != nil {
		return fmt.Errorf("key file ACL: %w", err)
	}
	return nil
}

// warnEnvelopeKeyFileACL warns when another principal can read the keyfile.
// The DACL is inspected as SDDL: an allow ACE whose SID is not the current
// user's and whose mask carries read access is reported.
func warnEnvelopeKeyFileACL(path string) {
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return
	}
	userSID := user.User.Sid.String()
	// SDDL form: D:<flags>(A;;<rights>;;;<sid>)...
	sddl := descriptor.String()
	daclIndex := strings.Index(sddl, "D:")
	if daclIndex < 0 {
		return
	}
	for _, ace := range strings.Split(sddl[daclIndex:], "(") {
		// SDDL ACE form: (ace_type;ace_flags;rights;object_guid;inherit_object_guid;account_sid)
		fields := strings.Split(strings.TrimSuffix(ace, ")"), ";")
		if len(fields) != 6 || !strings.EqualFold(fields[0], "A") {
			continue
		}
		mask := fields[2]
		sid := fields[5]
		if sid == "" || sid == userSID {
			continue
		}
		// Generic read, generic all, or any of the file read bits.
		numericMask, _ := strconv.ParseUint(mask, 0, 32)
		if strings.Contains(mask, "GR") || strings.Contains(mask, "GA") || strings.Contains(mask, "FA") || strings.Contains(mask, "FR") ||
			numericMask&(uint64(windows.GENERIC_READ)|uint64(windows.GENERIC_ALL)|uint64(windows.FILE_READ_DATA)) != 0 {
			log.Printf("-transcode-envelope-key init-file:%s: the key file grants %s access; restrict it to the owner", path, sid)
			return
		}
	}
}

// readEnvelopeLeaf checks the opened handle against the rooted directory entry,
// refusing symlinks and substitutions before reading key bytes.
func readEnvelopeLeaf(root *os.Root, name string) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("key file is not a regular file")
	}
	file, err := root.Open(name)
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
		return nil, fmt.Errorf("key file changed during open")
	}
	return readBoundedEnvelopeKey(file)
}
