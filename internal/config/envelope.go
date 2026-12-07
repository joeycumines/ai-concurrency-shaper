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
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// envelopeKeySpec is one configuration scope's loaded envelope-key sources.
// An empty spec inherits the ephemeral default; disabled is the explicit
// "none" opt-out.
type envelopeKeySpec struct {
	disabled bool
	keys     [][]byte
}

type envelopeSourceKind uint8

const (
	envelopeSourceEnv envelopeSourceKind = iota + 1
	envelopeSourceFile
	envelopeSourceInitFile
)

type parsedEnvelopeSource struct {
	raw  string
	kind envelopeSourceKind
	arg  string
}

type parsedEnvelopeScope struct {
	disabled bool
	sources  []parsedEnvelopeSource
}

// minEnvelopeKeyBytes is the security level of the envelope's MAC.
const minEnvelopeKeyBytes = 32

// incompleteKeyFileError marks an empty or too-short key file read, which on a
// non-hardlink filesystem can occur transiently while a concurrent starter is
// writing the newly created O_EXCL file.
type incompleteKeyFileError struct {
	err error
}

func (e incompleteKeyFileError) Error() string { return e.err.Error() }
func (e incompleteKeyFileError) Unwrap() error { return e.err }

// initKeyReadBackoffs bounds convergence retries when init-file falls back to
// O_EXCL on a filesystem without hard links and a concurrent reader opens the
// newly created file before its bytes land. Normal POSIX os.Link creations and
// valid existing files succeed on attempt 0 with zero delay.
var initKeyReadBackoffs = []time.Duration{
	1 * time.Millisecond,
	2 * time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
}

// resolveReasoningEnvelopes validates, loads, and wires every provider's
// envelope codec after all providers have resolved. Phasing syntax validation
// and read-only source loading ahead of init-file creation ensures no key file
// is written to disk when any flag, provider, or read-only source fails
// validation. Parsed keys stay local to this function so Provider retains no
// duplicate raw master-key copies after codecs are built, and startup mode
// logging runs only after every codec succeeds.
func (c *Config) resolveReasoningEnvelopes() error {
	multi := len(c.Providers) > 1
	providerErr := func(index int, err error) error {
		if !multi {
			return err
		}
		return fmt.Errorf("provider section %d: %w", index+1, err)
	}

	// Phase 1: pure syntax and none-exclusivity validation across server and
	// every provider (including non-transcoding providers), with zero I/O.
	serverParsed, err := parseEnvelopeSources(c.Server.TranscodeEnvelopeKeys)
	if err != nil {
		return err
	}
	providerParsed := make([]parsedEnvelopeScope, len(c.Providers))
	for i, p := range c.Providers {
		parsed, err := parseEnvelopeSources(p.TranscodeEnvelopeKeys)
		if err != nil {
			return providerErr(i, err)
		}
		providerParsed[i] = parsed
	}

	// Phase 2: load read-only env: and file: sources into per-source slots so
	// original key ordering is preserved when init-file: sources run in Phase 3.
	serverSlots := make([][][]byte, len(serverParsed.sources))
	providerSlots := make([][][][]byte, len(c.Providers))
	for i := range providerParsed {
		providerSlots[i] = make([][][]byte, len(providerParsed[i].sources))
	}

	loadReadOnly := func(parsed parsedEnvelopeScope, slots [][][]byte) error {
		for j, src := range parsed.sources {
			switch src.kind {
			case envelopeSourceEnv:
				keys, err := loadEnvEnvelopeKey(src.raw, src.arg)
				if err != nil {
					return err
				}
				slots[j] = keys
			case envelopeSourceFile:
				keys, err := readEnvelopeKeyFile(src.arg)
				if err != nil {
					return fmt.Errorf("-transcode-envelope-key %s: %w", src.raw, err)
				}
				slots[j] = keys
			}
		}
		return nil
	}
	if err := loadReadOnly(serverParsed, serverSlots); err != nil {
		return err
	}
	for i := range providerParsed {
		if err := loadReadOnly(providerParsed[i], providerSlots[i]); err != nil {
			return providerErr(i, err)
		}
	}

	// Phase 3: create or read init-file: sources only after every pure check
	// and read-only source across the entire configuration has succeeded.
	loadInitFiles := func(parsed parsedEnvelopeScope, slots [][][]byte) error {
		for j, src := range parsed.sources {
			if src.kind != envelopeSourceInitFile {
				continue
			}
			keys, err := initEnvelopeKeyFile(src.arg)
			if err != nil {
				return fmt.Errorf("-transcode-envelope-key %s: %w", src.raw, err)
			}
			slots[j] = keys
		}
		return nil
	}
	if err := loadInitFiles(serverParsed, serverSlots); err != nil {
		return err
	}
	for i := range providerParsed {
		if err := loadInitFiles(providerParsed[i], providerSlots[i]); err != nil {
			return providerErr(i, err)
		}
	}

	flattenScope := func(disabled bool, slots [][][]byte) envelopeKeySpec {
		spec := envelopeKeySpec{disabled: disabled}
		for _, keys := range slots {
			spec.keys = append(spec.keys, keys...)
		}
		return spec
	}
	serverSpec := flattenScope(serverParsed.disabled, serverSlots)

	// Phase 4: resolve each provider's effective spec and assemble the
	// symmetric sibling-key graph across explicit and ephemeral providers. Only
	// a provider that actually transcodes can seal an envelope, so only its
	// keys become sibling hints.
	effective := make([]envelopeKeySpec, len(c.Providers))
	var explicitSiblingKeys [][]byte
	needsEphemeral := false
	for i, p := range c.Providers {
		if len(p.TranscodeEnvelopeKeys) == 0 {
			effective[i] = serverSpec
		} else {
			effective[i] = flattenScope(providerParsed[i].disabled, providerSlots[i])
		}
		if len(p.transcodeMappings) == 0 {
			continue
		}
		switch {
		case effective[i].disabled:
		case len(effective[i].keys) > 0:
			explicitSiblingKeys = append(explicitSiblingKeys, effective[i].keys...)
		default:
			needsEphemeral = true
		}
	}

	if needsEphemeral {
		ephemeral, err := transcode.NewEphemeralReasoningCodec(explicitSiblingKeys...)
		if err != nil {
			return err
		}
		c.ephemeralReasoningCodec = ephemeral
	}

	codecs := make([]*transcode.ReasoningCodec, len(c.Providers))
	for i, p := range c.Providers {
		if len(p.transcodeMappings) == 0 {
			continue
		}
		spec := effective[i]
		var codec *transcode.ReasoningCodec
		switch {
		case spec.disabled:
			// Explicitly off: nil codec means the exact keyless behavior.
		case len(spec.keys) > 0:
			codec, err = transcode.NewReasoningCodecWithSiblingKeys(explicitSiblingKeys, spec.keys...)
			if err != nil {
				return fmt.Errorf("provider %q: -transcode-envelope-key: %w", effectiveName(p), err)
			}
			if c.ephemeralReasoningCodec != nil {
				codec = codec.WithSiblingCodecs(c.ephemeralReasoningCodec)
			}
		default:
			codec = c.ephemeralReasoningCodec
		}
		codecs[i] = codec
	}

	for i, p := range c.Providers {
		if len(p.transcodeMappings) == 0 {
			continue
		}
		for j := range p.transcodeMappings {
			p.transcodeMappings[j].Mapping.ReasoningCodec = codecs[i]
		}
		logReasoningEnvelopeMode(p, codecs[i])
	}
	return nil
}

// logReasoningEnvelopeMode names the active mode at startup. It never logs a
// key, a key identifier, or any other secret byte.
func logReasoningEnvelopeMode(p *Provider, codec *transcode.ReasoningCodec) {
	name := effectiveName(p)
	switch {
	case codec == nil:
		log.Printf("transcode: provider %q: reasoning envelopes disabled (-transcode-envelope-key none)", name)
	case codec.Ephemeral():
		log.Printf("transcode: provider %q: reasoning envelopes enabled (ephemeral process key; single-process only - configure -transcode-envelope-key to preserve across restarts/replicas, or none to disable)", name)
	default:
		log.Printf("transcode: provider %q: reasoning envelopes enabled (%d configured key(s); first seals, all verify)", name, codec.KeyCount())
	}
}

// parseEnvelopeSources validates one scope's -transcode-envelope-key syntax and
// none-exclusivity without touching the environment or filesystem.
func parseEnvelopeSources(sources []string) (parsedEnvelopeScope, error) {
	if len(sources) == 0 {
		return parsedEnvelopeScope{}, nil
	}
	var out parsedEnvelopeScope
	for _, raw := range sources {
		if raw == "none" {
			if len(sources) != 1 {
				return parsedEnvelopeScope{}, errors.New("-transcode-envelope-key: none must be the only source in its scope")
			}
			out.disabled = true
			continue
		}
		kind, arg, ok := strings.Cut(raw, ":")
		switch {
		case ok && kind == "env" && validEnvVarName(arg):
			out.sources = append(out.sources, parsedEnvelopeSource{raw: raw, kind: envelopeSourceEnv, arg: arg})
		case ok && kind == "file" && arg != "":
			out.sources = append(out.sources, parsedEnvelopeSource{raw: raw, kind: envelopeSourceFile, arg: arg})
		case ok && kind == "init-file" && arg != "":
			out.sources = append(out.sources, parsedEnvelopeSource{raw: raw, kind: envelopeSourceInitFile, arg: arg})
		default:
			return parsedEnvelopeScope{}, errors.New("-transcode-envelope-key: want env:VAR, file:PATH, init-file:PATH, or none")
		}
	}
	return out, nil
}

func loadEnvEnvelopeKey(raw, name string) ([][]byte, error) {
	secret, err := auth.NewEnvSecretSource(name).Secret(context.Background())
	if err != nil {
		return nil, fmt.Errorf("-transcode-envelope-key %s: %w", raw, err)
	}
	key := strings.TrimSpace(secret)
	if len(key) < minEnvelopeKeyBytes {
		return nil, fmt.Errorf("-transcode-envelope-key %s: the key must be at least %d bytes", raw, minEnvelopeKeyBytes)
	}
	return [][]byte{[]byte(key)}, nil
}

// readEnvelopeKeyFile reads a key file bounded to maxSecretFileBytes. A file
// with one line is the original single-key form; a file with several non-blank
// lines is a key set (first seals, all verify). Blank lines and lines whose
// first non-space character is '#' are ignored so a keyset file can be
// documented in place.
func readEnvelopeKeyFile(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSecretFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	if len(raw) > maxSecretFileBytes {
		return nil, fmt.Errorf("key file %s exceeds the %d byte bound", path, maxSecretFileBytes)
	}
	return parseEnvelopeKeyLines(path, raw)
}

func parseEnvelopeKeyLines(path string, raw []byte) ([][]byte, error) {
	var keys [][]byte
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) < minEnvelopeKeyBytes {
			return nil, incompleteKeyFileError{
				err: fmt.Errorf("key file %s: the key on line %d must be at least %d bytes", path, i+1, minEnvelopeKeyBytes),
			}
		}
		keys = append(keys, []byte(line))
	}
	if len(keys) == 0 {
		return nil, incompleteKeyFileError{
			err: fmt.Errorf("key file %s contains no key", path),
		}
	}
	return keys, nil
}

// readEnvelopeKeyFileRetry reads path, retrying briefly only when the file
// appears empty or truncated (such as during a concurrent O_EXCL fallback write
// on a filesystem without hard links). Missing files, valid files, and I/O
// errors return immediately with zero delay.
func readEnvelopeKeyFileRetry(path string) ([][]byte, error) {
	keys, err := readEnvelopeKeyFile(path)
	if err == nil {
		return keys, nil
	}
	if _, incomplete := errors.AsType[incompleteKeyFileError](err); !incomplete {
		return nil, err
	}
	for _, delay := range initKeyReadBackoffs {
		time.Sleep(delay)
		keys, err = readEnvelopeKeyFile(path)
		if err == nil {
			return keys, nil
		}
		if _, incomplete := errors.AsType[incompleteKeyFileError](err); !incomplete {
			return nil, err
		}
	}
	return nil, err
}

// initEnvelopeKeyFile reads the key file, creating one at the operator-named
// path when it does not exist. Creation is an atomic hard link from a private
// temporary file in the same directory, so concurrent starts converge on
// exactly one key and no reader ever observes a partially written file.
func initEnvelopeKeyFile(path string) ([][]byte, error) {
	return initEnvelopeKeyFileWithLink(path, os.Link)
}

func initEnvelopeKeyFileWithLink(path string, linkFn func(oldname, newname string) error) ([][]byte, error) {
	keys, err := readEnvelopeKeyFileRetry(path)
	if err == nil {
		warnEnvelopeKeyFileMode(path)
		return keys, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if createErr := createEnvelopeKeyFileWithLink(path, linkFn); createErr != nil && !errors.Is(createErr, fs.ErrExist) {
		return nil, createErr
	}
	keys, err = readEnvelopeKeyFileRetry(path)
	if err != nil {
		return nil, err
	}
	warnEnvelopeKeyFileMode(path)
	return keys, nil
}

func createEnvelopeKeyFileWithLink(path string, linkFn func(oldname, newname string) error) error {
	master := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, master); err != nil {
		return fmt.Errorf("generate a key: %w", err)
	}
	content := []byte(base64.StdEncoding.EncodeToString(master) + "\n")

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".envelope-key.tmp-*")
	if err != nil {
		return fmt.Errorf("create a temporary key file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("set key file permissions: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("write key file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync key file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close key file: %w", err)
	}
	if err := linkFn(tmpName, path); err == nil {
		return nil
	} else if errors.Is(err, fs.ErrExist) {
		return err
	} else if !isHardLinkUnsupported(err) {
		return fmt.Errorf("link key file %s: %w", path, err)
	}

	// The filesystem does not support hard links. Fall back to an exclusive
	// create; concurrent readers use readEnvelopeKeyFileRetry to converge once
	// the single write completes.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// warnEnvelopeKeyFileMode warns when a Unix key file is readable by another
// user. Windows reports synthetic permission bits, so the check is skipped
// there and the README documents the ACL caveat.
func warnEnvelopeKeyFileMode(path string) {
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		log.Printf("-transcode-envelope-key init-file:%s: key file permissions %04o allow other users to read the key; use 0600", path, perm)
	}
}
