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

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// runAuthFile writes a ChatGPT subscription credential document in the shape
// the proxy reads (auth_mode plus a tokens object), preserving any members an
// existing document already carries. Suites use it to seed an isolated mount
// credential without a real account.
func runAuthFile(args []string) error {
	fs := newFlagSet("authfile")
	path := fs.String("path", "", "credential document path (required)")
	mode := fs.String("mode", "chatgpt", "auth_mode to write: chatgpt or siwc")
	access := fs.String("access", "", "access token (required)")
	refresh := fs.String("refresh", "", "refresh token")
	idToken := fs.String("id-token", "", "ID token")
	account := fs.String("account", "", "ChatGPT account id")
	clientID := fs.String("client-id", "", "OAuth client id")
	scope := fs.String("scope", "", "granted scope")
	expiresIn := fs.Duration("expires-in", time.Hour, "access-token lifetime from now")
	earliest := fs.Duration("earliest-refresh-in", 0, "earliest proactive refresh from now (omitted when zero)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *path == "" || *access == "" {
		return errors.New("-path and -access are required")
	}
	if *mode != "chatgpt" && *mode != "siwc" {
		return errors.New("-mode must be chatgpt or siwc")
	}
	document := map[string]any{}
	if existing, err := os.ReadFile(*path); err == nil {
		if err := json.Unmarshal(existing, &document); err != nil {
			return fmt.Errorf("existing credential document: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tokens := map[string]any{}
	if raw, ok := document["tokens"]; ok {
		existing, ok := raw.(map[string]any)
		if !ok {
			return errors.New("existing tokens member is not an object")
		}
		tokens = existing
	}
	now := time.Now()
	set := func(name, value string) {
		if value != "" {
			tokens[name] = value
		}
	}
	set("access_token", *access)
	set("refresh_token", *refresh)
	set("id_token", *idToken)
	set("account_id", *account)
	set("client_id", *clientID)
	set("scope", *scope)
	if *expiresIn != 0 {
		tokens["expires_at"] = now.Add(*expiresIn).UTC().Format(time.RFC3339)
	}
	if *earliest != 0 {
		tokens["earliest_refresh_at"] = now.Add(*earliest).UTC().Format(time.RFC3339)
	}
	document["auth_mode"] = *mode
	document["tokens"] = tokens
	output, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(*path)
	tmp, err := os.CreateTemp(dir, ".authfile-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(output, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), *path)
}
