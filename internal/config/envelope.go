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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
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

	// Mode is inline, reference, or hybrid; SpillBytes is the hybrid
	// threshold on encoded inline bytes; SingleUse deletes a reference after
	// its first authorized open.
	Mode       string
	SpillBytes int
	SingleUse  bool

	// Reference store configuration. Store is memory, empty, or a
	// redis:// / rediss:// URL; StoreAuth is the credential source.
	Store         string
	StoreAuth     string
	StoreUser     string
	StoreCA       string
	StoreCert     string
	StoreKey      string
	StoreCapacity int
	StoreMaxBytes int64
	StoreTTL      time.Duration
	StoreTimeout  time.Duration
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
		Mode:             dualScalar(p.sectionSet("transcode-envelope-mode"), own.Mode, server.Mode, ""),
		SpillBytes:       dualScalar(p.sectionSet("transcode-envelope-spill-bytes"), own.SpillBytes, server.SpillBytes, 0),
		SingleUse:        dualScalar(p.sectionSet("transcode-envelope-reference-single-use"), own.SingleUse, server.SingleUse, false),
		Store:            dualScalar(p.sectionSet("transcode-envelope-store"), own.Store, server.Store, ""),
		StoreAuth:        dualScalar(p.sectionSet("transcode-envelope-store-auth"), own.StoreAuth, server.StoreAuth, ""),
		StoreUser:        dualScalar(p.sectionSet("transcode-envelope-store-user"), own.StoreUser, server.StoreUser, ""),
		StoreCA:          dualScalar(p.sectionSet("transcode-envelope-store-ca"), own.StoreCA, server.StoreCA, ""),
		StoreCert:        dualScalar(p.sectionSet("transcode-envelope-store-cert"), own.StoreCert, server.StoreCert, ""),
		StoreKey:         dualScalar(p.sectionSet("transcode-envelope-store-key"), own.StoreKey, server.StoreKey, ""),
		StoreCapacity:    dualScalar(p.sectionSet("transcode-envelope-store-capacity"), own.StoreCapacity, server.StoreCapacity, 0),
		StoreMaxBytes:    dualScalar(p.sectionSet("transcode-envelope-store-max-bytes"), own.StoreMaxBytes, server.StoreMaxBytes, 0),
		StoreTTL:         dualScalar(p.sectionSet("transcode-envelope-store-ttl"), own.StoreTTL, server.StoreTTL, 0),
		StoreTimeout:     dualScalar(p.sectionSet("transcode-envelope-store-timeout"), own.StoreTimeout, server.StoreTimeout, 0),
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
	artifactBytes, requestBytes := e.MaxArtifactBytes, e.MaxRequestBytes
	if artifactBytes == 0 {
		artifactBytes = transcode.DefaultMaxEnvelopeArtifactBytes
	}
	if requestBytes == 0 {
		requestBytes = 8 << 20
	}
	if artifactBytes > requestBytes {
		return errors.New("-transcode-envelope-max-artifact-bytes cannot exceed -transcode-envelope-max-request-bytes")
	}
	return nil
}

// configured returns a codec view carrying these settings. The zero settings
// return the codec itself, so the shared ephemeral codec keeps its identity
// when nothing overrides its defaults; otherwise a copy is configured, because
// the underlying codec may be shared by several providers.
func (e envelopeSettings) configured(codec *transcode.ReasoningCodec, store transcode.ReasoningReferenceStore) *transcode.ReasoningCodec {
	if codec == nil {
		return nil
	}
	if e == (envelopeSettings{}) && store == nil {
		return codec
	}
	out := *codec
	e.apply(&out)
	out.Store = store
	return &out
}

// apply configures a codec with the settings.
func (e envelopeSettings) apply(codec *transcode.ReasoningCodec) {
	if codec == nil {
		return
	}
	if e.Mode != "" {
		codec.Mode = e.Mode
	}
	if e.SpillBytes > 0 {
		codec.SpillBytes = e.SpillBytes
	}
	codec.SingleUse = e.SingleUse
	if e.StoreTTL > 0 {
		codec.StoreTTL = e.StoreTTL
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
	envelopeSourceExec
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
// loadEnvelopeCodecs runs the staged key load (pure validation, read-only
// sources, active-scope init-files, sibling graph) and returns one codec per
// provider plus the ephemeral codec. It never mutates live state: a reload that
// fails here leaves the published snapshot untouched.
// resolveReasoningEnvelopes validates, loads, and wires every provider's
// envelope codec after all providers have resolved. Phasing syntax validation
// and read-only source loading ahead of init-file creation ensures no key file
// is written to disk when any flag, provider, or read-only source fails
// validation. Parsed keys stay local to this function so Provider retains no
// duplicate raw master-key copies after codecs are built, and startup mode
// logging runs only after every codec succeeds.
// loadEnvelopeCodecs runs the staged key load (pure validation, read-only
// sources, active-scope init-files, sibling graph) and returns one codec per
// provider plus the ephemeral codec. It never mutates live state: a reload that
// fails here leaves the published snapshot untouched.
func (c *Config) loadEnvelopeCodecs(ctx context.Context) (codecs []*transcode.ReasoningCodec, ephemeral *transcode.ReasoningCodec, err error) {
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
		return nil, nil, err
	}
	providerParsed := make([]parsedEnvelopeScope, len(c.Providers))
	for i, p := range c.Providers {
		parsed, err := parseEnvelopeSources(p.TranscodeEnvelopeKeys)
		if err != nil {
			return nil, nil, providerErr(i, err)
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
			case envelopeSourceExec:
				keys, err := loadExecEnvelopeKey(ctx, src.arg, c.Server.TranscodeEnvelopeKeyExecTimeout)
				if err != nil {
					return err
				}
				slots[j] = keys
			}
		}
		return nil
	}
	if err := loadReadOnly(serverParsed, serverSlots); err != nil {
		return nil, nil, err
	}
	for i := range providerParsed {
		if err := loadReadOnly(providerParsed[i], providerSlots[i]); err != nil {
			return nil, nil, providerErr(i, err)
		}
	}

	// Phase 3: create or read init-file: sources only after every pure check
	// and read-only source across the entire configuration has succeeded.
	// Creation happens only for scopes an active transcoding mapping actually
	// consumes: an unused server or provider scope never writes a key file.
	serverConsumed := false
	for _, p := range c.Providers {
		serverConsumed = serverConsumed || (len(p.transcodeMappings) > 0 && len(p.TranscodeEnvelopeKeys) == 0)
	}
	loadInitFiles := func(parsed parsedEnvelopeScope, slots [][][]byte, active bool) error {
		if !active {
			return nil
		}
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
	if err := loadInitFiles(serverParsed, serverSlots, serverConsumed); err != nil {
		return nil, nil, err
	}
	for i := range providerParsed {
		if err := loadInitFiles(providerParsed[i], providerSlots[i], len(c.Providers[i].transcodeMappings) > 0); err != nil {
			return nil, nil, providerErr(i, err)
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

	// Two distinct keys anywhere across server and provider scopes must not
	// collide on the truncated 64-bit identifier: an envelope could not name
	// one unambiguously.
	seenKids := make(map[[8]byte][]byte)
	checkKeyIDs := func(keys [][]byte) error {
		for _, key := range keys {
			kid, err := transcode.EnvelopeKeyID(key)
			if err != nil {
				return err
			}
			if existing, ok := seenKids[kid]; ok && !bytes.Equal(existing, key) {
				return fmt.Errorf("-transcode-envelope-key: two distinct keys collide on key identifier %x; choose different keys", kid)
			}
			seenKids[kid] = key
		}
		return nil
	}
	if err := checkKeyIDs(serverSpec.keys); err != nil {
		return nil, nil, err
	}
	for i := range effective {
		if err := checkKeyIDs(effective[i].keys); err != nil {
			return nil, nil, fmt.Errorf("provider %q: %w", effectiveName(c.Providers[i]), err)
		}
	}

	ephemeral = c.ephemeralReasoningCodec
	if needsEphemeral && ephemeral == nil {
		ephemeral, err = transcode.NewEphemeralReasoningCodec(explicitSiblingKeys...)
		if err != nil {
			return nil, nil, err
		}
	}

	codecs = make([]*transcode.ReasoningCodec, len(c.Providers))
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
				return nil, nil, fmt.Errorf("provider %q: -transcode-envelope-key: %w", effectiveName(p), err)
			}
			if ephemeral != nil {
				codec = codec.WithSiblingCodecs(ephemeral)
			}
		default:
			codec = ephemeral
		}
		codecs[i] = codec
	}
	return codecs, ephemeral, nil
}

// resolveReasoningEnvelopes validates, loads, and wires every provider's
// envelope codec after all providers have resolved. Startup mode logging runs
// only after every codec succeeds.
func (c *Config) resolveReasoningEnvelopes() error {
	// The keyring must exist before the mappings are wired to it; the first
	// snapshot is published once every codec is known.
	if c.keyring == nil {
		c.keyring = transcode.NewEnvelopeKeyring()
	}
	if c.Server.TranscodeEnvelopeKeyExecTimeout < 0 {
		return errors.New("-transcode-envelope-key-exec-timeout must not be negative")
	}
	if interval := c.Server.TranscodeEnvelopeKeyReloadInterval; interval != 0 && interval < time.Second {
		return errors.New("-transcode-envelope-key-reload-interval must be zero or at least one second")
	}
	if err := c.Server.Envelope.validate(); err != nil {
		return err
	}
	if len(c.Providers) == 0 {
		if err := c.Server.Envelope.validateStore(); err != nil {
			return err
		}
	}
	// Validate every scope's transport and store configuration before any key
	// source is read or created, so a bad flag never leaves a key file behind.
	for _, p := range c.Providers {
		settings := p.effectiveEnvelopeSettings(c.Server.Envelope)
		if err := settings.validate(); err != nil {
			return fmt.Errorf("provider %q: %w", effectiveName(p), err)
		}
		if err := settings.validateStore(); err != nil {
			return fmt.Errorf("provider %q: %w", effectiveName(p), err)
		}
		if len(p.transcodeMappings) == 0 {
			continue
		}
		keySources := p.TranscodeEnvelopeKeys
		if len(keySources) == 0 {
			keySources = c.Server.TranscodeEnvelopeKeys
		}
		disabled := len(keySources) == 1 && keySources[0] == "none"
		if disabled && (settings.needsStore() || settings.Pad || settings.MaxAge != 0 || settings.BindPrefix) {
			return fmt.Errorf("provider %q: envelope transport and tuning cannot be used with -transcode-envelope-key none", effectiveName(p))
		}
		if strings.HasPrefix(settings.Store, "redis://") || strings.HasPrefix(settings.Store, "rediss://") {
			if len(keySources) == 0 || disabled {
				return fmt.Errorf("provider %q: Redis -transcode-envelope-store requires an explicit shared -transcode-envelope-key", effectiveName(p))
			}
		}
	}
	codecs, ephemeral, err := c.loadEnvelopeCodecs(context.Background())
	if err != nil {
		return err
	}
	c.ephemeralReasoningCodec = ephemeral

	stores := make(map[string]transcode.ReasoningReferenceStore)
	// rawStores keeps the unwrapped instance so every provider sharing one
	// store can still decide (for example) whether it is Redis-backed.
	rawStores := make(map[string]transcode.ReasoningReferenceStore)
	c.envelopeSettings = make([]envelopeSettings, len(c.Providers))
	c.envelopeStores = make([]transcode.ReasoningReferenceStore, len(c.Providers))
	for i, p := range c.Providers {
		if len(p.transcodeMappings) == 0 {
			continue
		}
		settings := p.effectiveEnvelopeSettings(c.Server.Envelope)
		if settings.needsStore() && codecs[i] == nil {
			return fmt.Errorf("provider %q: -transcode-envelope-mode reference or hybrid cannot be used with -transcode-envelope-key none", effectiveName(p))
		}
		// One store instance per distinct configuration, shared by every
		// provider that resolves to it and closed exactly once by Close.
		var store transcode.ReasoningReferenceStore
		var rawStore transcode.ReasoningReferenceStore
		if settings.Store != "" {
			identity := referenceStoreIdentity(settings)
			store = stores[identity]
			rawStore = rawStores[identity]
			if store == nil {
				rawStore, err = newReferenceStore(context.Background(), settings)
				if err != nil {
					return fmt.Errorf("provider %q: %w", effectiveName(p), err)
				}
				// One observed wrapper per shared store keeps the operation
				// counters exact and the gauges readable at scrape time.
				store = observeReferenceStore(c.serverCollector, rawStore, effectiveName(p))
				stores[identity] = store
				rawStores[identity] = rawStore
				c.referenceStores = append(c.referenceStores, store)
			}
		}
		if p.geminiSignatureStore != nil {
			p.geminiSignatureStore.BoundMaxAge(settings.MaxAge)
		}
		c.envelopeSettings[i] = settings
		c.envelopeStores[i] = store
		codec := settings.configured(codecs[i], store)
		// The published snapshot must carry the CONFIGURED codec: the
		// handler pins from the snapshot, so an unconfigured one would lose
		// the transport mode and store.
		codecs[i] = codec
		for j := range p.transcodeMappings {
			p.transcodeMappings[j].Mapping.ReasoningCodec = codec
		}
		// A Redis reference store also backs previous_response_id continuity,
		// so two replicas resolve each other's response ids.
		if _, redis := rawStore.(*transcode.RedisReferenceStore); !redis {
			// The in-process continuity store already serves a memory
			// backend; only a shared Redis needs the remote path.
			rawStore = nil
		}
		if rawStore != nil && p.continuityStore != nil {
			p.continuityStore.EnableRedis(store, p.continuityStore.TTL())
		}
		logReasoningEnvelopeMode(p, codec)
	}
	// Every provider's mapping reads through the one fleet-wide keyring, so a
	// reload flips all of them together.
	for _, p := range c.Providers {
		for j := range p.transcodeMappings {
			p.transcodeMappings[j].Mapping.ReasoningKeyring = c.keyring
			p.transcodeMappings[j].Mapping.ReasoningProviderKey = effectiveName(p)
		}
	}
	c.publishEnvelopeSnapshot(codecs)
	return nil
}

// publishEnvelopeSnapshot swaps the fleet-wide keyring atomically.
func (c *Config) publishEnvelopeSnapshot(codecs []*transcode.ReasoningCodec) {
	if c.keyring == nil {
		c.keyring = transcode.NewEnvelopeKeyring()
	}
	generation := uint64(1)
	if previous := c.keyring.Load(); previous != nil {
		generation = previous.Generation + 1
	}
	snapshot := &transcode.EnvelopeKeyringSnapshot{Codecs: map[string]*transcode.ReasoningCodec{}, Generation: generation}
	for i, p := range c.Providers {
		if len(p.transcodeMappings) == 0 {
			continue
		}
		snapshot.Codecs[effectiveName(p)] = codecs[i]
		if snapshot.SealKeyID == ([8]byte{}) && codecs[i] != nil {
			snapshot.SealKeyID = codecs[i].SealingKeyID()
		}
	}
	c.keyring.Store(snapshot)
}

// ReloadEnvelopeKeys re-reads every key source and publishes a new fleet-wide
// snapshot. Reloads are serialized by one coalescing mutex: a trigger arriving
// during a reload schedules exactly one follow-up and reports performed=false
// (its outcome belongs to that follow-up). A load failure retains the prior
// snapshot and returns its sanitized error.
func (c *Config) ReloadEnvelopeKeys(ctx context.Context) (performed bool, err error) {
	c.reloadMu.Lock()
	if c.reloading {
		c.reloadPending = true
		c.reloadMu.Unlock()
		return false, nil
	}
	c.reloading = true
	c.reloadMu.Unlock()
	for {
		err = c.reloadEnvelopeKeysOnce(ctx)
		c.reloadMu.Lock()
		if !c.reloadPending {
			c.reloading = false
			c.reloadMu.Unlock()
			return true, err
		}
		c.reloadPending = false
		c.reloadMu.Unlock()
	}
}

// reloadEnvelopeKeysOnce performs one reload attempt.
func (c *Config) reloadEnvelopeKeysOnce(ctx context.Context) error {
	codecs, ephemeral, err := c.loadEnvelopeCodecs(ctx)
	if err != nil {
		c.recordEnvelopeReload("error")
		return err
	}
	for i := range codecs {
		if i < len(c.envelopeSettings) {
			codecs[i] = c.envelopeSettings[i].configured(codecs[i], c.envelopeStores[i])
		}
	}
	c.ephemeralReasoningCodec = ephemeral
	c.publishEnvelopeSnapshot(codecs)
	c.recordEnvelopeReload("success")
	return nil
}

// recordEnvelopeReload reports one reload outcome to the server collector.
func (c *Config) recordEnvelopeReload(result string) {
	if c.serverCollector != nil {
		c.serverCollector.IncEnvelopeKeyringReload(result)
	}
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
	backend := "none"
	if codec.Store != nil {
		backend = "redis"
		switch named := codec.Store.(type) {
		case interface{ Backend() string }:
			backend = named.Backend()
		case *transcode.MemoryReferenceStore:
			backend = "memory"
		}
	}
	transport := codec.Mode
	if transport == "" {
		transport = transcode.EnvelopeModeInline
	}
	log.Printf("transcode: provider %q: reasoning envelopes enabled (envelope-mode=v2 key-count=%d sealing-kid=%s transport-mode=%s store-backend=%s mode-reason=%s)", name, codec.KeyCount(), kid, transport, backend, mode)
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
		case ok && kind == "exec" && arg != "":
			out.sources = append(out.sources, parsedEnvelopeSource{raw: raw, kind: envelopeSourceExec, arg: arg})
		default:
			return parsedEnvelopeScope{}, errors.New("-transcode-envelope-key: want env:VAR, file:PATH, init-file:PATH, exec:[JSON argv], or none")
		}
	}
	return out, nil
}

// envelopeExecOutputLimit bounds a key helper's retained stdout.
const envelopeExecOutputLimit = 64 << 10

// loadExecEnvelopeKey runs a no-shell key helper: stdin is /dev/null, stderr is
// discarded, stdout is bounded, and the error never carries the output.
func loadExecEnvelopeKey(parent context.Context, argument string, timeout time.Duration) ([][]byte, error) {
	var argv []string
	if err := json.Unmarshal([]byte(argument), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
		return nil, errors.New(`-transcode-envelope-key: exec: requires a JSON array of strings, e.g. exec:["/abs/cmd","arg"]`)
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, argv[0], argv[1:]...)
	command.WaitDelay = time.Second
	output := &boundedHelperOutput{limit: envelopeExecOutputLimit}
	command.Stdout = output
	err := command.Run()
	if output.buffer.Len() > envelopeExecOutputLimit {
		return nil, fmt.Errorf("-transcode-envelope-key: exec output exceeds %d bytes", envelopeExecOutputLimit)
	}
	if err != nil {
		return nil, errors.New("-transcode-envelope-key: exec helper failed")
	}
	return parseEnvelopeKeyset("exec: key helper", output.buffer.Bytes())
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

func loadEnvEnvelopeKey(raw, name string) ([][]byte, error) {
	secret, err := auth.NewEnvSecretSource(name).Secret(context.Background())
	if err != nil {
		return nil, fmt.Errorf("-transcode-envelope-key %s: %w", raw, err)
	}
	return parseEnvelopeKeyset(raw, []byte(secret))
}

// readEnvelopeKeyFile reads a key file bounded to maxSecretFileBytes and parses
// it as a keyset.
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
