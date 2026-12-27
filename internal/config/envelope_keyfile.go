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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// A key file is a newline-separated keyset: blank lines and lines whose first
// non-space character is '#' are ignored, and every other line is one key,
// spelled as `base64:<std-or-url>`, `hex:<hex>`, or a raw trimmed string. The
// init-file creator writes a framed, self-terminating record so a truncated
// publication is detectable:
//
//	# acs-keyfile-v2 sha256=<hex>
//	base64:<key>
//	# end
//
// The ordinary parser reads it too, because both metadata lines are comments.

// Framed record markers.
const (
	envelopeKeyFileHeader  = "# acs-keyfile-v2 sha256="
	envelopeKeyFileTrailer = "# end"
)

// envelopeKeyFileRecord formats one framed keyfile record.
func envelopeKeyFileRecord(key []byte) []byte {
	sum := sha256.Sum256(key)
	return []byte(fmt.Sprintf("%s%s\nbase64:%s\n%s\n",
		envelopeKeyFileHeader,
		hex.EncodeToString(sum[:]),
		base64.StdEncoding.EncodeToString(key),
		envelopeKeyFileTrailer,
	))
}

// envelopeKeyFileComplete reports whether raw is a complete framed record whose
// checksum matches its key. It decides whether an existing init-file is a
// complete winner's output, and it runs ONLY inside the publication lock path:
// ordinary loads parse the file with the plain keyset parser, so an
// operator-edited keyfile with a stale checksum still loads.
func envelopeKeyFileComplete(raw []byte) bool {
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 3 ||
		!strings.HasPrefix(lines[0], envelopeKeyFileHeader) ||
		lines[2] != envelopeKeyFileTrailer {
		return false
	}
	encoded, ok := strings.CutPrefix(lines[1], "base64:")
	if !ok {
		return false
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:]) == strings.TrimPrefix(lines[0], envelopeKeyFileHeader)
}

// parseEnvelopeKeyset parses key lines. Every key must be at least 32 bytes and
// not one repeated byte (a placeholder, never a credential); byte-identical
// keys deduplicate, preserving the first (sealing) position.
func parseEnvelopeKeyset(name string, raw []byte) ([][]byte, error) {
	var keys [][]byte
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, err := decodeEnvelopeKeyLine(line)
		if err != nil {
			return nil, fmt.Errorf("key file %s: line %d: %w", name, i+1, err)
		}
		if len(key) < minEnvelopeKeyBytes {
			return nil, fmt.Errorf("key file %s: the key on line %d must be at least %d bytes", name, i+1, minEnvelopeKeyBytes)
		}
		if degenerateEnvelopeKey(key) {
			return nil, fmt.Errorf("key file %s: the key on line %d is one repeated byte, not a credential", name, i+1)
		}
		duplicate := false
		for _, existing := range keys {
			if bytes.Equal(existing, key) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("key file %s contains no key", name)
	}
	return keys, nil
}

// decodeEnvelopeKeyLine decodes one key line's spelling.
func decodeEnvelopeKeyLine(line string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(line, "base64:"); ok {
		if key, err := base64.StdEncoding.DecodeString(rest); err == nil {
			return key, nil
		}
		return base64.URLEncoding.DecodeString(rest)
	}
	if rest, ok := strings.CutPrefix(line, "hex:"); ok {
		return hex.DecodeString(rest)
	}
	return []byte(line), nil
}

// degenerateEnvelopeKey reports a key that is one repeated byte.
func degenerateEnvelopeKey(key []byte) bool {
	for _, b := range key {
		if b != key[0] {
			return false
		}
	}
	return true
}

// envelopeKeyFileUsable reports whether an existing init-file can be the
// winner: a complete framed record, or any file the ordinary keyset parser
// accepts (an operator-edited keyfile is a legitimate winner).
func envelopeKeyFileUsable(raw []byte) bool {
	if envelopeKeyFileComplete(raw) {
		return true
	}
	_, err := parseEnvelopeKeyset("", raw)
	return err == nil
}
