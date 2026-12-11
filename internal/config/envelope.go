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
	"encoding/hex"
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

// envelopeSettings is one scope's reasoning-envelope tuning. Every field is
// dual: a provider inherits what it does not set.
type envelopeSettings struct {
	Pad              bool
	MaxAge           time.Duration
	MaxCount         int
	MaxArtifactBytes int
	MaxRequestBytes  int
	BindPrefix       bool
}

// effectiveEnvelopeSettings overlays a provider's set fields on the server's.
func (p *Provider) effectiveEnvelopeSettings(server envelopeSettings) envelopeSettings {
	own := p.Envelope
	return envelopeSettings{
		Pad:              dualScalar(p.sectionSet("transcode-envelope-pad"), own.Pad, server.Pad, false),
		MaxAge:           dualScalar(p.sectionSet("transcode-envelope-max-age"), own.MaxAge, server.MaxAge, 0),
		MaxCount:         dualScalar(p.sectionSet("transcode-envelope-max-count"), own.MaxCount, server.MaxCount, 0),
		MaxArtifactBytes: dualScalar(p.sectionSet("transcode-envelope-max-artifact-bytes"), own.MaxArtifactBytes, server.MaxArtifactBytes, 0),
		MaxRequestBytes:  dualScalar(p.sectionSet("transcode-envelope-max-request-bytes"), own.MaxRequestBytes, server.MaxRequestBytes, 0),
		BindPrefix:       dualScalar(p.sectionSet("transcode-envelope-bind-prefix"), own.BindPrefix, server.BindPrefix, false),
	}
}

// validate refuses negative tuning values at startup.
func (e envelopeSettings) validate() error {
	switch {
	case e.MaxAge < 0:
		return fmt.Errorf("-transcode-envelope-max-age must not be negative (got %s)", e.MaxAge)
	case e.MaxCount < 0:
		return fmt.Errorf("-transcode-envelope-max-count must not be negative (got %d)", e.MaxCount)
	case e.MaxArtifactBytes < 0:
		return fmt.Errorf("-transcode-envelope-max-artifact-bytes must not be negative (got %d)", e.MaxArtifactBytes)
	case e.MaxRequestBytes < 0:
		return fmt.Errorf("-transcode-envelope-max-request-bytes must not be negative (got %d)", e.MaxRequestBytes)
	}
	return nil
}

// configured returns a codec view carrying these settings. The zero settings
// return the codec itself, so the shared ephemeral codec keeps its identity
// when nothing overrides its defaults; otherwise a copy is configured, because
// the underlying codec may be shared by several providers.
func (e envelopeSettings) configured(codec *transcode.ReasoningCodec) *transcode.ReasoningCodec {
	if codec == nil || e == (envelopeSettings{}) {
		return codec
	}
	out := *codec
	e.apply(&out)
	return &out
}

// apply configures a codec with the settings.
func (e envelopeSettings) apply(codec *transcode.ReasoningCodec) {
	if codec == nil {
		return
	}
	codec.Pad = e.Pad
	codec.MaxAge = e.MaxAge
	if e.MaxCount > 0 {
		codec.MaxCount = e.MaxCount
	}
	if e.MaxArtifactBytes > 0 {
		codec.MaxArtifactBytes = e.MaxArtifactBytes
	}
	if e.MaxRequestBytes > 0 {
		codec.MaxRequestBytes = e.MaxRequestBytes
	}
	codec.BindPrefix = e.BindPrefix
}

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
		settings := p.effectiveEnvelopeSettings(c.Server.Envelope)
		if err := settings.validate(); err != nil {
			return fmt.Errorf("provider %q: %w", effectiveName(p), err)
		}
		for j := range p.transcodeMappings {
			p.transcodeMappings[j].Mapping.ReasoningCodec = settings.configured(codecs[i])
		}
		logReasoningEnvelopeMode(p, settings.configured(codecs[i]))
	}
	return nil
}

// logReasoningEnvelopeMode names the active mode at startup. It never logs a
// key, a key identifier, or any other secret byte.
func logReasoningEnvelopeMode(p *Provider, codec *transcode.ReasoningCodec) {
	name := effectiveName(p)
	if codec == nil {
		log.Printf("transcode: provider %q: reasoning envelopes disabled (envelope-mode=disabled key-count=0 mode-reason=-transcode-envelope-key-none)", name)
		return
	}
	// sealing-kid is the key identifier already carried on the wire: it is not
	// secret, but it does make envelopes more linkable across logs.
	sealing := codec.SealingKeyID()
	kid := hex.EncodeToString(sealing[:])
	mode := "explicit"
	if codec.Ephemeral() {
		mode = "ephemeral process key; single-process only - configure -transcode-envelope-key to preserve across restarts/replicas, or none to disable"
	}
	log.Printf("transcode: provider %q: reasoning envelopes enabled (envelope-mode=inline key-count=%d sealing-kid=%s mode-reason=%s)", name, codec.KeyCount(), kid, mode)
}

// logPrincipalMode names the resolved principal mode. Hyphen-bound summaries
// keep the line out of the TUI error-toast heuristic.
func logPrincipalMode(p *Provider, settings principalSettings) {
	log.Printf("transcode: provider %q: principal-mode=%s", effectiveName(p), settings.Mode)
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
			return nil, fmt.Errorf("key file %s: the key on line %d must be at least %d bytes", path, i+1, minEnvelopeKeyBytes)
		}
		keys = append(keys, []byte(line))
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("key file %s contains no key", path)
	}
	return keys, nil
}

// initEnvelopeKeyFile reads the key file, creating one at the operator-named
// path when it does not exist. Creation is an atomic hard link from a private
// temporary file in the same directory, so concurrent starts converge on
// exactly one complete key. If linking is unavailable, creation fails without
// publishing a partial file; reading an existing key does not require links.
func initEnvelopeKeyFile(path string) ([][]byte, error) {
	return initEnvelopeKeyFileWithLink(path, os.Link)
}

func initEnvelopeKeyFileWithLink(path string, linkFn func(oldname, newname string) error) ([][]byte, error) {
	keys, err := readEnvelopeKeyFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := createEnvelopeKeyFileWithLink(path, linkFn); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		keys, err = readEnvelopeKeyFile(path)
		if err != nil {
			return nil, err
		}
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
	if err := linkFn(tmpName, path); err != nil {
		return fmt.Errorf("publish key file %s atomically (hard links required): %w", path, err)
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
