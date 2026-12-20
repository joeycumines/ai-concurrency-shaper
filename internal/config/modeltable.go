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
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// The global model table is one flat namespace shared by every provider:
//
//	entry = surrogate "@" provider "=" wire [ ";" facts ]
//	facts = fact *( ";" fact )
//	fact  = context=pos-int | max_output=pos-int | efforts=effort+... |
//	        modalities=modality+... | default | deprecated |
//	        cost_input=non-neg-decimal | cost_output=non-neg-decimal |
//	        tags=tag+... | description=desc | created=non-neg-int |
//	        via=native-dialect
//
// via is the one routing-active fact: it names the model's native upstream
// dialect (responses, messages, or chat) so natively served routes can
// forward with only the model identifier rewritten. max_output is the second
// routing-relevant fact: a Gemini client that omits maxOutputTokens, routed to
// the Anthropic Messages upstream (which requires max_tokens), takes it as the
// output ceiling. Every other fact stays presentation-only: validated and
// frozen for the served catalog, never read by a resolution or rendering path.
//
// The first '=' splits the surrogate@provider left side from the wire id and
// facts; the first '@' splits the surrogate from the provider; the first ';'
// splits the wire id from the facts; '+' joins list values. A wire id is the
// upstream provider's own model identifier, so it is opaque to the shaper: no
// punctuation allowlist or length limit applies (ids like
// "~recursive/flint-latest:free" pass through verbatim). It must still be a
// non-empty, non-whitespace-only valid UTF-8 string free of control
// characters, and it cannot carry ';' because that starts the facts.
// Surrogates and providers are restricted to letters, digits, '.', '_' and '-'
// so a catalog-emitted identifier can never collide with a separator.
//
// Facts are presentation-only: they are validated and frozen for the served
// catalog, and no resolution or rendering path reads them.

const (
	modelTableMaxProviderLen    = 128
	modelTableMaxDescriptionLen = 1024
	// modelTableSummaryMaxListed bounds the startup summary listing so a large
	// catalog cannot flood the log.
	modelTableSummaryMaxListed = 50
)

const (
	modelTableFactVocabulary = "context, max_output, efforts, modalities, default, deprecated, cost_input, cost_output, tags, description, created, via, reasoning_group"
)

// modelTableEntry is one parsed -model-table entry. Facts stay inert here; only
// the surrogate, provider, and wire id participate in model resolution.
type modelTableEntry struct {
	Surrogate   string
	Provider    string
	Wire        string
	Context     *int
	MaxOutput   *int
	Efforts     []string
	Modalities  []string
	Default     bool
	Deprecated  bool
	CostInput   *float64
	CostOutput  *float64
	Tags        []string
	Description string
	Created     int64
	// Via is the one routing-active fact: the model's native upstream
	// dialect for natively served routes. Empty means unknown.
	Via transcode.NativeProtocol
	// ReasoningGroup names the target-compatibility group this model shares
	// with others known to run on the same backend. Empty means the exact
	// protocol and model.
	ReasoningGroup string
	Raw            string
}

// parseModelTableEntry parses and validates one raw -model-table value. Every
// failure names the raw entry verbatim so the operator sees the exact bytes.
func parseModelTableEntry(raw string) (modelTableEntry, error) {
	left, right, ok := strings.Cut(raw, "=")
	if !ok || left == "" {
		return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: want surrogate@provider=wire[;facts]", raw)
	}
	surrogate, provider, ok := strings.Cut(left, "@")
	if !ok {
		return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: want surrogate@provider=wire[;facts]", raw)
	}
	wire, facts, hasFacts := strings.Cut(right, ";")
	if surrogate == "" {
		return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty surrogate", raw)
	}
	if provider == "" {
		return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty provider", raw)
	}
	if err := validateModelTableWire(raw, wire); err != nil {
		return modelTableEntry{}, err
	}
	if !validModelTableSurrogate(surrogate) {
		return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid surrogate %q: want 1-128 chars of [A-Za-z0-9._-]", raw, surrogate)
	}
	if !validModelTableIdent(provider, modelTableMaxProviderLen) {
		return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid provider %q: want 1-128 chars of [A-Za-z0-9._-]", raw, provider)
	}
	entry := modelTableEntry{Surrogate: surrogate, Provider: provider, Wire: wire, Raw: raw}
	if !hasFacts {
		return entry, nil
	}

	seen := make(map[string]struct{}, 4)
	for segment := range strings.SplitSeq(facts, ";") {
		key, _, _ := strings.Cut(segment, "=")
		if segment == "" || hasControlRune(segment) ||
			(strings.TrimSpace(segment) != segment && strings.TrimSpace(key) != "description") {
			return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty fact", raw)
		}
		key, value, hasValue := strings.Cut(segment, "=")
		// The empty-fact guard above deliberately tolerates surrounding
		// whitespace on a description segment (its value may be padded), so
		// the key can arrive padded too. Trim it so the tolerated spelling
		// reaches the fact switch instead of dying as an unknown fact.
		key = strings.TrimSpace(key)
		if _, dup := seen[key]; dup {
			return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: duplicate fact %q", raw, key)
		}
		switch key {
		case "context", "max_output":
			n, ok := parseModelTablePositiveInt(value)
			if !hasValue || !ok {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid %s %q: want 1-999999999", raw, key, value)
			}
			if key == "context" {
				entry.Context = &n
			} else {
				entry.MaxOutput = &n
			}
		case "efforts", "modalities":
			values, err := parseModelTableList(raw, key, value)
			if err != nil {
				return modelTableEntry{}, err
			}
			if key == "efforts" {
				entry.Efforts = values
			} else {
				entry.Modalities = values
			}
		case "default":
			if hasValue {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: fact %q takes no value", raw, key)
			}
			if entry.Deprecated {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: default and deprecated cannot combine", raw)
			}
			entry.Default = true
		case "deprecated":
			if hasValue {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: fact %q takes no value", raw, key)
			}
			if entry.Default {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: default and deprecated cannot combine", raw)
			}
			entry.Deprecated = true
		case "cost_input", "cost_output":
			f, ok := parseModelTableNonNegativeFloat(value)
			if !hasValue || !ok {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid %s %q: want non-negative decimal", raw, key, value)
			}
			if key == "cost_input" {
				entry.CostInput = &f
			} else {
				entry.CostOutput = &f
			}
		case "tags":
			if !hasValue || value == "" {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty tags fact", raw)
			}
			tags, err := parseModelTableTags(raw, value)
			if err != nil {
				return modelTableEntry{}, err
			}
			entry.Tags = tags
		case "description":
			value = strings.TrimSpace(value)
			if !hasValue || value == "" {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty description", raw)
			}
			if !utf8.ValidString(value) {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid description: must be valid UTF-8", raw)
			}
			if len(value) > modelTableMaxDescriptionLen {
				return modelTableEntry{}, fmt.Errorf(
					"invalid -model-table %q: description exceeds %d bytes",
					raw,
					modelTableMaxDescriptionLen,
				)
			}
			entry.Description = value
		case "created":
			if !hasValue || value == "" {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty created fact", raw)
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 || n > transcode.MaxModelCreatedUnix {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid created %q: want an RFC3339 year 1970-9999 timestamp", raw, value)
			}
			entry.Created = n
		case "via":
			if !hasValue || value == "" {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: empty via fact", raw)
			}
			via, err := transcode.ParseNativeProtocol(value)
			if err != nil {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: %w", raw, err)
			}
			entry.Via = via
		case "reasoning_group":
			if !hasValue || !transcode.ValidReasoningGroup(value) {
				return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: invalid reasoning_group %q: want 1-128 chars of [A-Za-z0-9._-]", raw, value)
			}
			entry.ReasoningGroup = value
		default:
			return modelTableEntry{}, fmt.Errorf("invalid -model-table %q: unknown fact %q (want %s)", raw, key, modelTableFactVocabulary)
		}
		seen[key] = struct{}{}
	}
	return entry, nil
}

// parseModelTableList parses a '+' joined list fact value against its closed
// vocabulary.
func parseModelTableList(raw, key, value string) ([]string, error) {
	values := strings.Split(value, "+")
	for _, item := range values {
		switch key {
		case "efforts":
			if !transcode.ValidModelEffort(item) {
				return nil, fmt.Errorf("invalid -model-table %q: unknown effort %q (want %s)", raw, item, strings.Join(transcode.ModelEfforts, ", "))
			}
		case "modalities":
			if !transcode.ValidModelModality(item) {
				return nil, fmt.Errorf("invalid -model-table %q: unknown modality %q (want %s)", raw, item, strings.Join(transcode.ModelModalities, ", "))
			}
		}
	}
	return values, nil
}

// parseModelTablePositiveInt accepts decimal 1..999999999 with no sign and no
// whitespace. The length bound keeps the conversion free of overflow.
func parseModelTablePositiveInt(value string) (int, bool) {
	if value == "" || len(value) > len("999999999") {
		return 0, false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

func validModelTableDecimalSyntax(value string) bool {
	i := 0
	digits := 0
	for i < len(value) && value[i] >= '0' && value[i] <= '9' {
		i++
		digits++
	}
	if i < len(value) && value[i] == '.' {
		i++
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return false
	}
	if i < len(value) && (value[i] == 'e' || value[i] == 'E') {
		i++
		if i < len(value) && (value[i] == '+' || value[i] == '-') {
			i++
		}
		exponentDigits := 0
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
			exponentDigits++
		}
		if exponentDigits == 0 {
			return false
		}
	}
	return i == len(value)
}

func parseModelTableNonNegativeFloat(value string) (float64, bool) {
	if value == "" || len(value) > 32 || !validModelTableDecimalSyntax(value) {
		return 0, false
	}
	f, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Signbit(f) {
		return 0, false
	}
	if f == 0 {
		mantissa := value
		if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
			mantissa = mantissa[:i]
		}
		if strings.ContainsAny(mantissa, "123456789") {
			return 0, false
		}
	}
	return f, true
}

func parseModelTableTags(raw, value string) ([]string, error) {
	parts := strings.Split(value, "+")
	for _, tag := range parts {
		if !validModelTableIdent(tag, 64) {
			return nil, fmt.Errorf("invalid -model-table %q: invalid tag %q: want 1-64 chars of [A-Za-z0-9._-]", raw, tag)
		}
	}
	return parts, nil
}

// hasControlRune reports whether s contains any control character: ASCII
// C0/DEL as well as the Unicode C1 range (U+0080-U+009F, including U+009B
// CSI), so terminal escape sequences cannot ride a fact or wire id into a
// startup log line.
func hasControlRune(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// validateModelTableWire enforces structural hygiene on an opaque upstream
// wire id without imposing a punctuation allowlist or length limit: it must be
// valid UTF-8 (so JSON serialization forwards it verbatim instead of
// silently substituting U+FFFD), free of control characters (which would
// inject into the unquoted ModelTableSummary log line and break HTTP URLs at
// request time), and not whitespace-only.
func validateModelTableWire(raw, wire string) error {
	if !utf8.ValidString(wire) {
		return fmt.Errorf("invalid -model-table %q: invalid wire id %q: must be valid UTF-8", raw, wire)
	}
	if hasControlRune(wire) {
		return fmt.Errorf("invalid -model-table %q: invalid wire id %q: must not contain control characters", raw, wire)
	}
	if strings.TrimSpace(wire) == "" {
		return fmt.Errorf("invalid -model-table %q: empty wire id", raw)
	}
	return nil
}

func validModelTableSurrogate(s string) bool {
	return transcode.ValidCatalogIdent(s)
}

// validModelTableIdent validates a length-parameterized identifier (provider,
// tag) under the same rune set as transcode.ValidCatalogIdent, which owns the
// fixed-cap surrogate grammar. The rune set is deliberately duplicated here
// rather than parameterized there so the shared grammar keeps exactly one
// spelling of its cap.

func validModelTableIdent(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// resolveModelTable parses, validates, and freezes the global -model-table. It
// runs after validateMulti derived every effective provider name and before any
// provider resolves, so a bad table fails startup before any socket binds.
// Zero configured entries skip everything and leave provider resolution exactly
// as it was.
func (c *Config) resolveModelTable() error {
	if len(c.Server.ModelTable) == 0 {
		c.modelTable = nil
		c.modelTableByProvider = nil
		return nil
	}

	entries := make([]modelTableEntry, 0, len(c.Server.ModelTable))
	seenSurrogate := make(map[string]struct{}, len(c.Server.ModelTable))
	for _, raw := range c.Server.ModelTable {
		entry, err := parseModelTableEntry(raw)
		if err != nil {
			return err
		}
		if _, dup := seenSurrogate[entry.Surrogate]; dup {
			return fmt.Errorf("duplicate -model-table surrogate %q", entry.Surrogate)
		}
		seenSurrogate[entry.Surrogate] = struct{}{}
		entries = append(entries, entry)
	}

	for _, p := range c.Providers {
		if len(p.TranscodeModelMap) > 0 {
			return fmt.Errorf("-model-table and -transcode-model cannot be combined (provider %q): configure the global table only", effectiveName(p))
		}
	}

	known := make([]string, 0, len(c.Providers))
	for _, p := range c.Providers {
		known = append(known, effectiveName(p))
	}
	sort.Strings(known)
	knownSet := make(map[string]struct{}, len(known))
	for _, name := range known {
		knownSet[name] = struct{}{}
	}
	if len(c.Providers) > 0 {
		for _, entry := range entries {
			if _, ok := knownSet[entry.Provider]; !ok {
				return fmt.Errorf("unknown -model-table provider %q in %q: no provider named %q (known: %s)",
					entry.Provider, entry.Raw, entry.Provider, strings.Join(known, ", "))
			}
		}
	}

	byProvider := make(map[string][]modelTableEntry, len(c.Providers))
	for _, name := range known {
		for _, entry := range entries {
			if entry.Provider == name {
				byProvider[name] = append(byProvider[name], cloneModelTableEntry(entry))
			}
		}
	}
	for _, p := range c.Providers {
		var defaults []string
		for _, entry := range byProvider[effectiveName(p)] {
			if entry.Default {
				defaults = append(defaults, entry.Surrogate)
			}
		}
		if len(defaults) > 1 {
			sort.Strings(defaults)
			return fmt.Errorf("duplicate -model-table default for provider %q: %q and %q", effectiveName(p), defaults[0], defaults[1])
		}
	}

	for _, p := range c.Providers {
		if !hasTranscodeRoutes(p) {
			continue
		}
		if len(byProvider[effectiveName(p)]) == 0 {
			return fmt.Errorf("provider %q has transcode routes but no -model-table entry names it", effectiveName(p))
		}
	}
	for _, p := range c.Providers {
		if len(byProvider[effectiveName(p)]) > 0 && !hasTranscodeRoutes(p) && !hasNativeRoutes(p) {
			return fmt.Errorf(
				"invalid -model-table provider %q: provider has no transcode or native routes, so catalog model identities cannot be resolved",
				effectiveName(p),
			)
		}
	}
	for _, p := range c.Providers {
		if !hasNativeRoutes(p) {
			continue
		}
		if len(byProvider[effectiveName(p)]) == 0 {
			return fmt.Errorf("provider %q has native routes but no -model-table entry names it", effectiveName(p))
		}
	}
	// A native route only engages for a model whose entry declares its
	// dialect. Warn when none do: the route would otherwise sit inert and
	// every request would fall through to transcode or transparent
	// handling without the model rewrite.
	for _, p := range c.Providers {
		if !hasNativeRoutes(p) {
			continue
		}
		hasVia := false
		for _, entry := range byProvider[effectiveName(p)] {
			if entry.Via != "" {
				hasVia = true
				break
			}
		}
		if !hasVia {
			log.Printf(
				"note: provider %q declares -native-route but no -model-table entry carries via=; native serving stays inert until a model declares its dialect",
				effectiveName(p),
			)
		}
	}

	c.modelTable = make([]modelTableEntry, len(entries))
	for i, entry := range entries {
		c.modelTable[i] = cloneModelTableEntry(entry)
	}
	c.modelTableByProvider = byProvider
	return nil
}

// hasTranscodeRoutes reports whether the provider configures any transcode
// route, preset, or explicit route pattern.
func hasTranscodeRoutes(p *Provider) bool {
	return len(p.TranscodeRoutes) > 0 ||
		p.TranscodeResponsesChat ||
		p.TranscodeMessagesChat ||
		p.TranscodeMessagesResponses ||
		p.TranscodeGeminiChat ||
		p.TranscodeGeminiResponses ||
		p.TranscodeGeminiMessages ||
		p.TranscodeResponsesGemini ||
		p.TranscodeMessagesGemini
}

// hasNativeRoutes reports whether the provider declares any natively
// served route.
func hasNativeRoutes(p *Provider) bool {
	return len(p.NativeRouteFlags) > 0
}

func cloneModelTableEntry(entry modelTableEntry) modelTableEntry {
	cloned := entry
	if entry.Context != nil {
		value := *entry.Context
		cloned.Context = &value
	}
	if entry.MaxOutput != nil {
		value := *entry.MaxOutput
		cloned.MaxOutput = &value
	}
	if entry.CostInput != nil {
		value := *entry.CostInput
		cloned.CostInput = &value
	}
	if entry.CostOutput != nil {
		value := *entry.CostOutput
		cloned.CostOutput = &value
	}
	cloned.Efforts = slices.Clone(entry.Efforts)
	cloned.Modalities = slices.Clone(entry.Modalities)
	cloned.Tags = slices.Clone(entry.Tags)
	return cloned
}

// ModelTableSummary renders the single startup summary of the configured global
// table, or "" when no table is configured. Entries list sorted by surrogate
// then provider, each as surrogate@provider->wire followed by its facts in
// canonical order when present; the listing is bounded.
func (c *Config) ModelTableSummary() string {
	if len(c.modelTable) == 0 {
		return ""
	}
	entries := slices.Clone(c.modelTable)
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Surrogate != entries[j].Surrogate {
			return entries[i].Surrogate < entries[j].Surrogate
		}
		return entries[i].Provider < entries[j].Provider
	})

	providers := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		providers[entry.Provider] = struct{}{}
	}

	listed := min(len(entries), modelTableSummaryMaxListed)
	parts := make([]string, 0, listed)
	for _, entry := range entries[:listed] {
		parts = append(parts, entry.Surrogate+"@"+entry.Provider+"->"+entry.Wire+entry.factSuffix())
	}
	summary := fmt.Sprintf("model table: %d surrogates across %d providers: %s",
		len(entries), len(providers), strings.Join(parts, ", "))
	if len(entries) > listed {
		summary += fmt.Sprintf(", ... (+%d more)", len(entries)-listed)
	}
	return summary
}

// factSuffix renders the entry's presentation-only facts in canonical key
// order, or "" when the entry carries none.
func (e modelTableEntry) factSuffix() string {
	var parts []string
	if e.Context != nil {
		parts = append(parts, "context="+strconv.Itoa(*e.Context))
	}
	if e.CostInput != nil {
		parts = append(parts, "cost_input="+strconv.FormatFloat(*e.CostInput, 'f', -1, 64))
	}
	if e.CostOutput != nil {
		parts = append(parts, "cost_output="+strconv.FormatFloat(*e.CostOutput, 'f', -1, 64))
	}
	if e.Created > 0 {
		parts = append(parts, "created="+strconv.FormatInt(e.Created, 10))
	}
	if e.Default {
		parts = append(parts, "default")
	}
	if e.Deprecated {
		parts = append(parts, "deprecated")
	}
	if e.Description != "" {
		parts = append(parts, "description="+e.Description)
	}
	if len(e.Efforts) > 0 {
		parts = append(parts, "efforts="+strings.Join(e.Efforts, "+"))
	}
	if e.MaxOutput != nil {
		parts = append(parts, "max_output="+strconv.Itoa(*e.MaxOutput))
	}
	if len(e.Modalities) > 0 {
		parts = append(parts, "modalities="+strings.Join(e.Modalities, "+"))
	}
	if len(e.Tags) > 0 {
		parts = append(parts, "tags="+strings.Join(e.Tags, "+"))
	}
	if e.Via != "" {
		parts = append(parts, "via="+string(e.Via))
	}
	if e.ReasoningGroup != "" {
		parts = append(parts, "reasoning_group="+e.ReasoningGroup)
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// modelMapFromTable projects one provider's frozen table subset into the
// existing ModelMap.Exact, so the existing resolution path serves requests
// unchanged. The projection is the only mapping set for a provider whose table
// has entries: identity fallback is disabled and every unlisted surrogate is a
// local client error.
func modelMapFromTable(subset []modelTableEntry) transcode.ModelMap {
	exact := make(map[string]transcode.ModelMapping, len(subset))
	for _, entry := range subset {
		mapping := transcode.ModelMapping{
			ClientModel:         entry.Surrogate,
			UpstreamModel:       entry.Wire,
			ClientResponseModel: entry.Surrogate,
			Via:                 entry.Via,
			ReasoningGroup:      entry.ReasoningGroup,
		}
		if entry.MaxOutput != nil {
			value := *entry.MaxOutput
			mapping.MaxOutput = &value
		}
		exact[entry.Surrogate] = mapping
	}
	return transcode.ModelMap{
		Exact:              exact,
		AllowIdentity:      false,
		RequireExplicitMap: true,
	}
}

// resolveModelCatalog builds this provider's frozen catalog snapshot from its
// model-table subset and resolved mappings. A provider with no entries gets no
// catalog (nil), so its discovery route stays a transparent passthrough.
func (p *Provider) resolveModelCatalog(modelTable []modelTableEntry) {
	p.modelCatalog = nil
	if len(modelTable) == 0 {
		return
	}
	catalog := transcode.CatalogConfig{
		ProviderName: effectiveName(p),
		Models:       make([]transcode.CatalogModel, 0, len(modelTable)),
		// Defaults match the ecosystem observation for mounts with no chat
		// mapping; a chat mapping's resolved capabilities override below.
		ParallelToolCalls: true,
		StructuredOutputs: true,
	}
	for _, entry := range modelTable {
		model := transcode.CatalogModel{
			Surrogate:   entry.Surrogate,
			Provider:    entry.Provider,
			Efforts:     slices.Clone(entry.Efforts),
			Modalities:  slices.Clone(entry.Modalities),
			Default:     entry.Default,
			Deprecated:  entry.Deprecated,
			Tags:        slices.Clone(entry.Tags),
			Description: entry.Description,
			Created:     entry.Created,
		}
		if entry.Context != nil {
			value := *entry.Context
			model.Context = &value
		}
		if entry.MaxOutput != nil {
			value := *entry.MaxOutput
			model.MaxOutput = &value
		}
		if entry.CostInput != nil {
			value := *entry.CostInput
			model.CostInput = &value
		}
		if entry.CostOutput != nil {
			value := *entry.CostOutput
			model.CostOutput = &value
		}
		catalog.Models = append(catalog.Models, model)
	}
	capabilitiesSet := false
	for i := range p.transcodeMappings {
		mapping := &p.transcodeMappings[i].Mapping
		switch mapping.ClientProtocol {
		case transcode.ClientResponses:
			catalog.ServesResponses = true
		case transcode.ClientMessages:
			catalog.ServesMessages = true
		}
		if !capabilitiesSet && mapping.UpstreamProtocol == transcode.UpstreamChatCompletions {
			catalog.ParallelToolCalls = mapping.ChatCapabilities.ParallelToolCalls
			catalog.StructuredOutputs = mapping.ChatCapabilities.StructuredOutputs
			capabilitiesSet = true
		}
	}
	for i := range p.nativeRoutes {
		switch p.nativeRoutes[i].Protocol {
		case transcode.NativeResponses:
			catalog.ServesResponses = true
		case transcode.NativeMessages:
			catalog.ServesMessages = true
		}
	}
	p.modelCatalog = &catalog
}

// ModelCatalog returns a deep copy of this provider's frozen catalog snapshot,
// or false when no -model-table entry names it.
func (p *Provider) ModelCatalog() (transcode.CatalogConfig, bool) {
	if p.modelCatalog == nil {
		return transcode.CatalogConfig{}, false
	}
	out := *p.modelCatalog
	out.Models = make([]transcode.CatalogModel, len(p.modelCatalog.Models))
	for i, model := range p.modelCatalog.Models {
		model.Efforts = slices.Clone(model.Efforts)
		model.Modalities = slices.Clone(model.Modalities)
		model.Tags = slices.Clone(model.Tags)
		if model.Context != nil {
			value := *model.Context
			model.Context = &value
		}
		if model.MaxOutput != nil {
			value := *model.MaxOutput
			model.MaxOutput = &value
		}
		if model.CostInput != nil {
			value := *model.CostInput
			model.CostInput = &value
		}
		if model.CostOutput != nil {
			value := *model.CostOutput
			model.CostOutput = &value
		}
		out.Models[i] = model
	}
	return out, true
}

// ModelTable returns a deep copy of the configured global model table entries as CatalogModel snapshots.
func (c *Config) ModelTable() []transcode.CatalogModel {
	if len(c.modelTable) == 0 {
		return nil
	}
	out := make([]transcode.CatalogModel, len(c.modelTable))
	for i, entry := range c.modelTable {
		model := transcode.CatalogModel{
			Surrogate:   entry.Surrogate,
			Provider:    entry.Provider,
			Efforts:     slices.Clone(entry.Efforts),
			Modalities:  slices.Clone(entry.Modalities),
			Default:     entry.Default,
			Deprecated:  entry.Deprecated,
			Tags:        slices.Clone(entry.Tags),
			Description: entry.Description,
			Created:     entry.Created,
		}
		if entry.Context != nil {
			v := *entry.Context
			model.Context = &v
		}
		if entry.MaxOutput != nil {
			v := *entry.MaxOutput
			model.MaxOutput = &v
		}
		if entry.CostInput != nil {
			v := *entry.CostInput
			model.CostInput = &v
		}
		if entry.CostOutput != nil {
			v := *entry.CostOutput
			model.CostOutput = &v
		}
		out[i] = model
	}
	return out
}
