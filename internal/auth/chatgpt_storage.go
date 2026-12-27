package auth

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const chatGPTDocumentLimit = 4 << 20

func decodeChatGPTJSON(r io.Reader, dst any) error {
	data, err := io.ReadAll(io.LimitReader(r, chatGPTDocumentLimit+1))
	if err != nil {
		return err
	}
	if len(data) > chatGPTDocumentLimit {
		return errors.New("ChatGPT credential document exceeds limit")
	}
	return jsonv2.Unmarshal(data, dst)
}

// acquireGrant serializes local and external writers. A canceled waiter
// must not start a refresh or hold a proxy slot behind a slow token exchange.
func (s *ChatGPTSource) acquireGrant(ctx context.Context) (string, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RefreshTimeout)
	defer cancel()
	select {
	case s.grant <- struct{}{}:
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	path, unlock, err := s.lock(ctx)
	if err != nil {
		<-s.grant
		return "", nil, err
	}
	return path, func() {
		unlock()
		<-s.grant
	}, nil
}

func (s *ChatGPTSource) lock(ctx context.Context) (string, func(), error) {
	path, err := filepath.Abs(s.cfg.CredentialFile)
	if err != nil {
		return "", nil, err
	}
	// Cooperate with Codex's older writer lock and current resolved-file commit lock.
	var releaseLegacy func()
	if s.cfg.SharedCodex {
		releaseLegacy, err = chatGPTLockFile(ctx, filepath.Join(filepath.Dir(path), "auth.lock"))
		if err != nil {
			return "", nil, err
		}
	}
	releaseOnError := func() {
		if releaseLegacy != nil {
			releaseLegacy()
		}
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		if !s.cfg.SharedCodex && resolved != path { // Ancestor symlinks are permitted; leaf symlink is not.
			if info, e := os.Lstat(path); e != nil || info.Mode()&os.ModeSymlink != 0 {
				releaseOnError()
				return "", nil, errors.New("isolated ChatGPT credential file cannot be a symlink")
			}
		}
		path = resolved
	} else if !errors.Is(err, os.ErrNotExist) {
		releaseOnError()
		return "", nil, err
	} else if s.cfg.SharedCodex {
		releaseOnError()
		return "", nil, errors.New("shared Codex credential file must already exist")
	}
	release, err := chatGPTLockFile(ctx, path+".lock")
	if err != nil {
		releaseOnError()
		return "", nil, err
	}
	return path, func() { release(); releaseOnError() }, nil
}

func (s *ChatGPTSource) read(path string) (map[string]json.RawMessage, chatGPTTokens, error) {
	file, err := openChatGPTFile(path)
	if err != nil {
		return nil, chatGPTTokens{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, chatGPTTokens{}, err
	}
	if !info.Mode().IsRegular() {
		return nil, chatGPTTokens{}, errors.New("ChatGPT credential file must be regular")
	}
	if err = checkChatGPTFile(file, info); err != nil {
		return nil, chatGPTTokens{}, err
	}
	doc := map[string]json.RawMessage{}
	if err = decodeChatGPTJSON(file, &doc); err != nil {
		return nil, chatGPTTokens{}, errors.New("invalid ChatGPT credential document")
	}
	var mode string
	if raw := doc["auth_mode"]; len(raw) > 0 {
		if err = json.Unmarshal(raw, &mode); err != nil {
			return nil, chatGPTTokens{}, errors.New("invalid ChatGPT credential mode")
		}
	}
	expected := "chatgpt"
	if s.cfg.Profile == ChatGPTSIWC {
		expected = "siwc"
	}
	if mode != expected {
		return nil, chatGPTTokens{}, errors.New("ChatGPT credential mode does not match profile")
	}
	var t chatGPTTokens
	if err = jsonv2.Unmarshal(doc["tokens"], &t); err != nil || t.AccessToken == "" {
		return nil, t, errors.New("invalid ChatGPT tokens")
	}
	if s.cfg.Profile == ChatGPTSIWC && (t.ClientID == "" || t.ClientID == "dynamic_agent_client") {
		return nil, t, errors.New("SIWC credential missing issued client ID")
	}
	return doc, t, nil
}

// save compares the used grant, preserving every unknown field in the latest document.
func (s *ChatGPTSource) save(path string, doc map[string]json.RawMessage, previous, next chatGPTTokens) error {
	current, stored, err := s.read(path)
	if errors.Is(err, os.ErrNotExist) && previous.AccessToken == "" {
		current = doc
	} else if err != nil {
		return err
	} else if stored.AccessToken != previous.AccessToken || stored.RefreshToken != previous.RefreshToken || stored.AccountID != previous.AccountID || stored.ClientID != previous.ClientID {
		return errors.New("ChatGPT grant changed before save")
	}
	if current == nil {
		current = map[string]json.RawMessage{}
	}
	// Only replace the token fields this implementation owns. Unknown nested metadata survives.
	values := map[string]json.RawMessage{}
	if raw := current["tokens"]; len(raw) > 0 {
		if err = json.Unmarshal(raw, &values); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	known := map[string]json.RawMessage{}
	if err = json.Unmarshal(encoded, &known); err != nil {
		return err
	}
	for k, v := range known {
		if s.cfg.SharedCodex {
			// The rest of the document belongs to Codex: its own members are
			// never blanked by a value this source did not obtain (a token
			// endpoint may omit id_token or scope).
			if k == "expires_at" || k == "earliest_refresh_at" || k == "client_id" {
				continue
			}
			if bytes.Equal(bytes.TrimSpace(v), []byte(`""`)) {
				continue
			}
		}
		values[k] = v
	}
	current["tokens"], err = json.Marshal(values)
	if err != nil {
		return err
	}
	mode := "chatgpt"
	if s.cfg.Profile == ChatGPTSIWC {
		mode = "siwc"
	}
	current["auth_mode"], err = json.Marshal(mode)
	if err != nil {
		return err
	}
	if s.cfg.SharedCodex {
		current["last_refresh"], err = json.Marshal(time.Now().UTC())
		if err != nil {
			return err
		}
	}
	output, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return err
	}
	if len(output) >= chatGPTDocumentLimit {
		return errors.New("ChatGPT credential document exceeds limit")
	}
	return atomicChatGPTWrite(path, append(output, '\n'))
}

func atomicChatGPTWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".chatgpt-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err = protectChatGPTFile(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = io.Copy(tmp, bytes.NewReader(data)); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = replaceChatGPTFile(tmp.Name(), path); err != nil {
		return err
	}
	return syncChatGPTDirectory(dir)
}
