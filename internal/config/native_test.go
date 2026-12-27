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
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestParseModelTableEntry_ViaFact proves the via fact accepts exactly the
// closed native-dialect vocabulary and rejects everything else.
func TestParseModelTableEntry_ViaFact(t *testing.T) {
	for _, via := range []string{"responses", "messages", "chat"} {
		entry, err := parseModelTableEntry("s@p=w;via=" + via)
		if err != nil {
			t.Fatalf("parseModelTableEntry via=%s: %v", via, err)
		}
		if entry.Via != transcode.NativeProtocol(via) {
			t.Fatalf("Via = %q, want %q", entry.Via, via)
		}
	}
	for _, raw := range []string{
		"s@p=w;via=",
		"s@p=w;via=chat-completions",
		"s@p=w;via=MESSAGES",
		"s@p=w;via=messages;via=chat",
	} {
		if _, err := parseModelTableEntry(raw); err == nil {
			t.Fatalf("parseModelTableEntry(%q): want error, got nil", raw)
		}
	}
}

// TestModelTable_ViaFactSuffix renders the routing-active fact in the
// startup summary like every other fact.
func TestModelTable_ViaFactSuffix(t *testing.T) {
	cfg := resolveModelTableArgs(t,
		"-upstream", "https://api.example.com",
		"-model-table", "s@example=wire;via=messages",
		"-native-route", "messages@/v1/messages",
	)
	summary := cfg.ModelTableSummary()
	want := "s@example->wire(via=messages)"
	if !strings.Contains(summary, want) {
		t.Fatalf("summary = %q, want substring %q", summary, want)
	}
}

// TestNativeTruncateEnumsFlagStampsMergedPolicy proves the provider flag
// resolves onto every native route with the merged loss policy, so the
// enum-truncation gate honors defaults, negations, and strict-defaults.
func TestNativeTruncateEnumsFlagStampsMergedPolicy(t *testing.T) {
	base := []string{
		"-upstream", "https://api.example.com",
		"-model-table", "c@example=chat-wire;via=chat",
		"-native-route", "chat@/v1/chat/completions",
	}
	withFlag := func(extra ...string) []proxyNativeRouteView {
		cfg := resolveModelTableArgs(t, append(append([]string{}, base...), extra...)...)
		routes := cfg.Providers[0].NativeRoutes()
		if len(routes) != 1 {
			t.Fatalf("native routes = %d, want 1", len(routes))
		}
		return []proxyNativeRouteView{{TruncateEnums: routes[0].TruncateEnums, Allows: routes[0].LossPolicy.Allows(transcode.FeatureToolSchemaEnumSize)}}
	}
	off := withFlag()
	if off[0].TruncateEnums {
		t.Fatal("TruncateEnums on by default, want off (byte-identical native serving)")
	}
	on := withFlag("-native-truncate-enums=true")
	if !on[0].TruncateEnums {
		t.Fatal("TruncateEnums off with -native-truncate-enums=true, want on")
	}
	if !on[0].Allows {
		t.Fatal("default policy denies tool_schema_enum_size, want approved (the CLI default carries it)")
	}
	negated := withFlag("-native-truncate-enums=true", "-transcode-allow-loss", "!tool_schema_enum_size")
	if !negated[0].TruncateEnums {
		t.Fatal("TruncateEnums off under negation, want on (the capability stays; the gate denies)")
	}
	if negated[0].Allows {
		t.Fatal("negated policy allows tool_schema_enum_size, want denied")
	}
	strict := withFlag("-native-truncate-enums=true", "-transcode-strict-defaults=true")
	if strict[0].Allows {
		t.Fatal("-transcode-strict-defaults allows tool_schema_enum_size, want denied")
	}
}

type proxyNativeRouteView struct {
	TruncateEnums         bool
	NormalizeAgentContext bool
	Allows                bool
}

// TestNativeNormalizeAgentContextFlagStampsRoutes proves the provider flag
// resolves onto every native route, off by default so byte-identical native
// serving remains the starting point.
func TestNativeNormalizeAgentContextFlagStampsRoutes(t *testing.T) {
	base := []string{
		"-upstream", "https://api.example.com",
		"-model-table", "r@example=resp-wire;via=responses",
		"-native-route", "responses@/v1/responses",
	}
	withFlag := func(extra ...string) proxyNativeRouteView {
		cfg := resolveModelTableArgs(t, append(append([]string{}, base...), extra...)...)
		routes := cfg.Providers[0].NativeRoutes()
		if len(routes) != 1 {
			t.Fatalf("native routes = %d, want 1", len(routes))
		}
		return proxyNativeRouteView{
			TruncateEnums:         routes[0].TruncateEnums,
			NormalizeAgentContext: routes[0].NormalizeAgentContext,
			Allows:                routes[0].LossPolicy.Allows(transcode.FeatureToolSchemaEnumSize),
		}
	}
	if got := withFlag(); got.NormalizeAgentContext {
		t.Fatal("NormalizeAgentContext on by default, want off (byte-identical native serving)")
	}
	if got := withFlag("-native-normalize-agent-context=true"); !got.NormalizeAgentContext {
		t.Fatal("NormalizeAgentContext off with -native-normalize-agent-context=true, want on")
	} else if got.TruncateEnums {
		t.Fatal("NormalizeAgentContext enabled TruncateEnums, want unrelated flag untouched")
	}
}

// TestResolveTranscode_NativeRoutes proves native declarations resolve with
// the projected model map (Via included), collide loudly with transcode
// routes, and require table coverage exactly like transcode routes.
func TestResolveTranscode_NativeRoutes(t *testing.T) {
	cfg := resolveModelTableArgs(t,
		"-upstream", "https://api.example.com",
		"-model-table", "s@example=wire;via=messages",
		"-model-table", "c@example=chat-wire;via=chat",
		"-transcode-responses-chat",
		"-native-route", "messages@/v1/messages",
		"-native-route", "chat@/v1/chat/completions",
	)
	routes := cfg.Providers[0].NativeRoutes()
	if len(routes) != 2 {
		t.Fatalf("native routes = %d, want 2", len(routes))
	}
	byPath := make(map[string]transcode.ModelMap)
	for _, nr := range routes {
		byPath[nr.RouteKey.Path] = nr.ModelMap
	}
	m, err := byPath["/v1/messages"].Resolve("s")
	if err != nil {
		t.Fatalf("Resolve(s): %v", err)
	}
	if m.UpstreamModel != "wire" || m.Via != transcode.NativeMessages {
		t.Fatalf("Resolve(s) = %+v, want wire model with messages via", m)
	}

	assertModelTableSemanticError(t, []string{
		"-upstream", "https://api.example.com",
		"-model-table", "s@example=wire;via=messages",
		"-native-route", "messages@/v1/messages",
		"-native-route", "messages@/v1/messages",
	}, "duplicate native route for client route POST /v1/messages")

	assertModelTableSemanticError(t, []string{
		"-model-table", "a@anthropic=w",
		"--provider=anthropic",
		"-upstream", "https://api.anthropic.com",
		"-prefix", "/anthropic",
		"-transcode-messages-chat",
		"--provider=openai",
		"-upstream", "https://api.openai.com",
		"-prefix", "/openai",
		"-native-route", "messages@/v1/messages",
	}, `provider "openai" has native routes but no -model-table entry names it`)

	assertModelTableSemanticError(t, []string{
		"-upstream", "https://api.example.com",
		"-model-table", "s@example=wire",
		"-native-route", "bogus@/v1/messages",
	}, `invalid native route "bogus@/v1/messages": unknown native protocol "bogus" (want responses, messages, chat, gemini, or interactions)`)
}

// TestResolveTranscode_OpencodePreset proves the -opencode flags resolve
// into the preset stamped on every mapping and native route.
func TestResolveTranscode_OpencodePreset(t *testing.T) {
	cfg := resolveModelTableArgs(t,
		"-upstream", "https://opencode.ai/zen",
		"-name", "zen",
		"-model-table", "s@zen=wire;via=messages",
		"-transcode-messages-chat",
		"-native-route", "chat@/v1/chat/completions",
		"-opencode",
		"-opencode-client", "tui",
	)
	preset := cfg.Providers[0].OpencodePreset()
	if !preset.Enabled {
		t.Fatal("preset not enabled")
	}
	if preset.Provider != "zen" {
		t.Fatalf("preset provider = %q, want zen", preset.Provider)
	}
	if preset.Client != "tui" {
		t.Fatalf("preset client = %q, want tui", preset.Client)
	}
	if preset.UserAgent != transcode.DefaultOpencodeUserAgent {
		t.Fatalf("preset UA = %q, want default", preset.UserAgent)
	}
	for _, m := range cfg.Providers[0].TranscodeMappings() {
		if !m.Mapping.Opencode.Enabled || m.Mapping.Opencode.Provider != "zen" {
			t.Fatalf("mapping preset = %+v, want enabled zen scope", m.Mapping.Opencode)
		}
	}
	for _, n := range cfg.Providers[0].NativeRoutes() {
		if n.Provider != "zen" {
			t.Fatalf("native route provider = %q, want zen", n.Provider)
		}
	}

	off := resolveModelTableArgs(t,
		"-upstream", "https://opencode.ai/zen",
		"-model-table", "s@opencode=w;via=messages",
		"-native-route", "messages@/v1/messages",
	)
	if off.Providers[0].OpencodePreset().Enabled {
		t.Fatal("preset enabled without -opencode")
	}
}

// TestResolveTranscode_NativeSharesRouteWithTranscode proves a native
// route may share its client route with a transcode mapping so one path
// serves both natively and by conversion.
func TestResolveTranscode_NativeSharesRouteWithTranscode(t *testing.T) {
	cfg := resolveModelTableArgs(t,
		"-upstream", "https://api.example.com",
		"-model-table", "s@example=wire;via=messages",
		"-transcode-messages-chat",
		"-native-route", "messages@/v1/messages",
	)
	if n := len(cfg.Providers[0].NativeRoutes()); n != 1 {
		t.Fatalf("native routes = %d, want 1", n)
	}
	if n := len(cfg.Providers[0].TranscodeMappings()); n != 1 {
		t.Fatalf("transcode mappings = %d, want 1", n)
	}
}

// TestResolveTranscode_NativeOnlyProviderCovered proves a provider with only
// native routes (no transcode mappings) resolves its table and catalog.
func TestResolveTranscode_NativeOnlyProviderCovered(t *testing.T) {
	cfg := resolveModelTableArgs(t,
		"-upstream", "https://api.example.com",
		"-model-table", "s@example=wire;via=messages",
		"-native-route", "messages@/v1/messages",
	)
	if n := len(cfg.Providers[0].TranscodeMappings()); n != 0 {
		t.Fatalf("transcode mappings = %d, want 0", n)
	}
	catalog, ok := cfg.Providers[0].ModelCatalog()
	if !ok {
		t.Fatal("ModelCatalog: want snapshot, got none")
	}
	if !catalog.ServesMessages || catalog.ServesResponses {
		t.Fatalf("catalog serves responses=%v messages=%v, want false/true",
			catalog.ServesResponses, catalog.ServesMessages)
	}
}
