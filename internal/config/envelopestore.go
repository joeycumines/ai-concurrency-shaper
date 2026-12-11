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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
	"github.com/joeycumines/ai-concurrency-shaper/internal/metrics"
	"github.com/joeycumines/ai-concurrency-shaper/internal/rcclient"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// needsStore reports whether the transport mode requires a reference store.
func (e envelopeSettings) needsStore() bool {
	return e.Mode == transcode.EnvelopeModeReference || e.Mode == transcode.EnvelopeModeHybrid
}

// validate checks the transport and store configuration at startup.
func (e envelopeSettings) validateStore() error {
	switch e.Mode {
	case "", transcode.EnvelopeModeInline, transcode.EnvelopeModeReference, transcode.EnvelopeModeHybrid:
	default:
		return fmt.Errorf("-transcode-envelope-mode: want inline, reference, or hybrid, got %q", e.Mode)
	}
	if e.needsStore() && e.Store == "" {
		return errors.New("-transcode-envelope-mode reference or hybrid requires -transcode-envelope-store")
	}
	switch {
	case e.Store == "", e.Store == "memory":
	case strings.HasPrefix(e.Store, "redis://"), strings.HasPrefix(e.Store, "rediss://"):
		if _, _, _, err := parseRedisStoreURL(e.Store); err != nil {
			return err
		}
	default:
		return fmt.Errorf("-transcode-envelope-store: want memory, redis://host:port[/db], or rediss://host:port[/db], got %q", redactStoreURL(e.Store))
	}
	if e.StoreAuth != "" {
		kind, arg, ok := strings.Cut(e.StoreAuth, ":")
		if !ok || arg == "" || (kind != "env" && kind != "file" && kind != "exec") {
			return fmt.Errorf("-transcode-envelope-store-auth: want env:VAR, file:PATH, or exec:[\"/abs/cmd\",...], got %q", e.StoreAuth)
		}
	}
	for name, value := range map[string]int64{
		"-transcode-envelope-store-capacity":   int64(e.StoreCapacity),
		"-transcode-envelope-store-max-bytes":  e.StoreMaxBytes,
		"-transcode-envelope-store-timeout-ms": e.StoreTimeout.Milliseconds(),
		"-transcode-envelope-store-ttl-ms":     e.StoreTTL.Milliseconds(),
		"-transcode-envelope-spill-bytes":      int64(e.SpillBytes),
	} {
		if value < 0 {
			return fmt.Errorf("%s must not be negative", name)
		}
	}
	return nil
}

// redactStoreURL hides any userinfo before a URL is echoed.
func redactStoreURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<unparseable>"
	}
	if parsed.User != nil {
		parsed.User = url.User("redacted")
	}
	return parsed.String()
}

// parseRedisStoreURL splits a Redis URL into address, database, and TLS flag.
func parseRedisStoreURL(raw string) (addr string, db int, secure bool, err error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		// The parse error embeds the raw URL, which may carry a credential.
		return "", 0, false, errors.New("-transcode-envelope-store: the value is not a valid URL")
	}
	if parsed.Scheme != "redis" && parsed.Scheme != "rediss" {
		return "", 0, false, fmt.Errorf("-transcode-envelope-store: unsupported scheme %q", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return "", 0, false, errors.New("-transcode-envelope-store: missing host")
	}
	addr = parsed.Host
	if parsed.Port() == "" {
		addr = parsed.Hostname() + ":6379"
	}
	if path := strings.Trim(parsed.Path, "/"); path != "" {
		db, err = strconv.Atoi(path)
		if err != nil || db < 0 {
			return "", 0, false, fmt.Errorf("-transcode-envelope-store: invalid database %q", path)
		}
	}
	return addr, db, parsed.Scheme == "rediss", nil
}

// referenceStoreIdentity names one shared store configuration. Providers with
// identical settings share one store instance, closed exactly once.
func referenceStoreIdentity(settings envelopeSettings) string {
	return strings.Join([]string{
		settings.Store, settings.StoreAuth, settings.StoreUser, settings.StoreCA,
		settings.StoreCert, settings.StoreKey, strconv.Itoa(settings.StoreCapacity),
		strconv.FormatInt(settings.StoreMaxBytes, 10), settings.StoreTTL.String(),
		settings.StoreTimeout.String(),
	}, "\x00")
}

// newReferenceStore builds one store from the settings.
func newReferenceStore(ctx context.Context, settings envelopeSettings) (transcode.ReasoningReferenceStore, error) {
	if settings.Store == "" || settings.Store == "memory" {
		return transcode.NewMemoryReferenceStore(transcode.MemoryReferenceConfig{
			Capacity: settings.StoreCapacity,
			MaxBytes: settings.StoreMaxBytes,
			TTL:      settings.StoreTTL,
		}), nil
	}
	addr, db, secure, err := parseRedisStoreURL(settings.Store)
	if err != nil {
		return nil, err
	}
	parsedStore, err := url.Parse(settings.Store)
	if err != nil {
		return nil, errors.New("-transcode-envelope-store: the value is not a valid URL")
	}
	cfg := transcode.RedisReferenceConfig{
		Addr:    addr,
		DB:      db,
		Timeout: settings.StoreTimeout,
	}
	if secure {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: parsedStore.Hostname()}
		if settings.StoreCA != "" {
			caPEM, err := rcclient.DecodeMaterial(settings.StoreCA)
			if err != nil {
				return nil, fmt.Errorf("-transcode-envelope-store-ca: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, errors.New("-transcode-envelope-store-ca: no certificate found")
			}
			tlsConfig.RootCAs = pool
		}
		if settings.StoreCert != "" || settings.StoreKey != "" {
			certPEM, err := rcclient.DecodeMaterial(settings.StoreCert)
			if err != nil {
				return nil, fmt.Errorf("-transcode-envelope-store-cert: %w", err)
			}
			keyPEM, err := rcclient.DecodeMaterial(settings.StoreKey)
			if err != nil {
				return nil, fmt.Errorf("-transcode-envelope-store-key: %w", err)
			}
			certificate, err := tls.X509KeyPair(certPEM, keyPEM)
			if err != nil {
				return nil, fmt.Errorf("-transcode-envelope-store-cert/-key: %w", err)
			}
			tlsConfig.Certificates = []tls.Certificate{certificate}
		}
		cfg.TLS = tlsConfig
	}
	// URL userinfo, when present, is the credential the operator embedded.
	if parsed, err := url.Parse(settings.Store); err == nil && parsed.User != nil {
		cfg.User = parsed.User.Username()
		cfg.Password, _ = parsed.User.Password()
	}
	if settings.StoreUser != "" {
		cfg.User = settings.StoreUser
	}
	if settings.StoreAuth != "" {
		timeout := settings.StoreTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		helperCtx, cancel := context.WithTimeout(ctx, timeout)
		credential, err := resolveStoreCredential(helperCtx, settings.StoreAuth)
		cancel()
		if err != nil {
			return nil, err
		}
		cfg.Password = credential
	}
	return transcode.NewRedisReferenceStore(ctx, cfg)
}

// resolveStoreCredential resolves the store credential source once at startup.
func resolveStoreCredential(ctx context.Context, source string) (string, error) {
	kind, arg, _ := strings.Cut(source, ":")
	switch kind {
	case "env":
		value, err := auth.NewEnvSecretSource(arg).Secret(ctx)
		if err != nil {
			return "", fmt.Errorf("-transcode-envelope-store-auth %s: %w", source, err)
		}
		return strings.TrimSpace(value), nil
	case "file":
		value, err := fileSecretSource(arg).Secret(ctx)
		if err != nil {
			return "", fmt.Errorf("-transcode-envelope-store-auth %s: %w", source, err)
		}
		return strings.TrimSpace(value), nil
	case "exec":
		var argv []string
		if err := json.Unmarshal([]byte(arg), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
			return "", fmt.Errorf(`-transcode-envelope-store-auth: exec: requires a JSON array of strings`)
		}
		out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
		if err != nil {
			return "", fmt.Errorf("-transcode-envelope-store-auth exec: %w", err)
		}
		return strings.TrimSpace(string(out)), nil
	default:
		return "", fmt.Errorf("-transcode-envelope-store-auth: want env:VAR, file:PATH, or exec:[...], got %q", source)
	}
}

// observedReferenceStore reports one shared store's operations and gauges.
// Exactly one wrapper exists per store instance, so no operation is counted
// twice.
type observedReferenceStore struct {
	inner     transcode.ReasoningReferenceStore
	collector *metrics.ServerCollector
	scope     string
	backend   string
}

// storeOutcome names one operation result for the metrics family.
func storeOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			return "timeout"
		}
		return "error"
	}
}

func (s *observedReferenceStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	err := s.inner.Put(ctx, key, value, ttl)
	s.collector.IncReferenceStoreOperation(s.scope, s.backend, "put", storeOutcome(err))
	return err
}

func (s *observedReferenceStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	value, ok, err := s.inner.Get(ctx, key)
	outcome := storeOutcome(err)
	if outcome == "ok" && !ok {
		outcome = "miss"
	}
	s.collector.IncReferenceStoreOperation(s.scope, s.backend, "get", outcome)
	return value, ok, err
}

func (s *observedReferenceStore) CompareAndDelete(ctx context.Context, key string, expected []byte) (bool, error) {
	deleted, err := s.inner.CompareAndDelete(ctx, key, expected)
	outcome := storeOutcome(err)
	if outcome == "ok" && !deleted {
		outcome = "miss"
	}
	s.collector.IncReferenceStoreOperation(s.scope, s.backend, "cas_delete", outcome)
	return deleted, err
}

func (s *observedReferenceStore) Stats() transcode.ReferenceStoreStats { return s.inner.Stats() }

// Backend names the underlying store for the startup summary.
func (s *observedReferenceStore) Backend() string { return s.backend }

func (s *observedReferenceStore) Close() error { return s.inner.Close() }

// storeBackend names a store for the metrics labels.
func storeBackend(store transcode.ReasoningReferenceStore) string {
	if _, memory := store.(*transcode.MemoryReferenceStore); memory {
		return "memory"
	}
	return "redis"
}

// observeReferenceStore wraps and registers one shared store exactly once.
func observeReferenceStore(collector *metrics.ServerCollector, store transcode.ReasoningReferenceStore, scope string) transcode.ReasoningReferenceStore {
	backend := storeBackend(store)
	if collector != nil {
		collector.RegisterReferenceStore(scope, backend, func() (int, int64, int64, int, int) {
			stats := store.Stats()
			return stats.Entries, stats.Bytes, stats.Evictions, stats.IdleConns, stats.OpenConns
		})
	}
	return &observedReferenceStore{inner: store, collector: collector, scope: scope, backend: backend}
}
