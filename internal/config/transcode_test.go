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
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/proxy"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

// TestParseTranscodeRoute verifies the -transcode-route value parsing with
// the clientProtocol@clientPath=upstreamProtocol@upstreamPath format.
func TestParseTranscodeRoute(t *testing.T) {
	m, err := parseTranscodeRoute("responses@/v1/responses=chat-completions@/v1/chat/completions")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.ClientRoute.Path != "/v1/responses" || m.UpstreamPath != "/v1/chat/completions" ||
		m.ClientProtocol != transcode.ClientResponses || m.UpstreamProtocol != transcode.UpstreamChatCompletions {
		t.Errorf("mapping = %+v", m)
	}
	if m.ClientRoute.Method != "POST" {
		t.Errorf("client route method = %q, want POST", m.ClientRoute.Method)
	}

	for _, bad := range []string{
		"",
		"responses@/v1/responses",
		"responses@/v1/responses=chat-completions",
		"@/v1/responses=chat-completions@/v1/chat/completions",
		"responses@=chat-completions@/v1/chat/completions",
		"responses@v1/responses=chat-completions@/v1/chat/completions",
		"responses@/v1/responses=chat-completions@v1/chat/completions",
	} {
		if _, err := parseTranscodeRoute(bad); err == nil {
			t.Errorf("parseTranscodeRoute(%q): want error", bad)
		}
	}
}

// TestParseTranscodeRouteChatClientRejected verifies chat-completions is
// rejected as a client protocol at parse time (chat is upstream-only).
func TestParseTranscodeRouteChatClientRejected(t *testing.T) {
	_, err := parseTranscodeRoute("chat-completions@/v1/chat/completions=responses@/v1/responses")
	if err == nil {
		t.Fatal("expected chat-completions client rejection")
	}
	if !strings.Contains(err.Error(), "upstream-only") {
		t.Fatalf("error = %v", err)
	}
}

// TestParseTranscodeRouteAtInPath verifies paths containing '@' parse
// correctly (the first '@' separates the protocol).
func TestParseTranscodeRouteAtInPath(t *testing.T) {
	m, err := parseTranscodeRoute("responses@/v1/models=chat-completions@/v1/models@predict")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if m.UpstreamPath != "/v1/models@predict" {
		t.Errorf("upstream path = %q, want /v1/models@predict", m.UpstreamPath)
	}
}

// TestBuildTranscodeMappings verifies the preset flags expand to the correct
// route mappings, appended after any explicit -transcode-route values, and
// that the sensible defaults are applied to every mapping.
func TestBuildTranscodeMappings(t *testing.T) {
	explicit := proxy.TranscodeMapping{
		ClientRoute:      mustRouteKey("POST", "/v1/custom"),
		ClientProtocol:   transcode.ClientResponses,
		UpstreamProtocol: transcode.UpstreamChatCompletions,
		UpstreamPath:     "/v1/upstream",
		ModelMap:         transcode.ModelMap{AllowIdentity: true},
		Auth:             transcode.AuthPolicy{Mode: transcode.AuthNone}}

	none, err := buildTranscodeMappings(nil, false, false, false, transcodeCLIOptions{lossPolicy: transcode.StrictLossPolicy()})
	if err != nil {
		t.Fatalf("no flags: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("no flags: mappings = %+v, want none", none)
	}

	all, err := buildTranscodeMappings(
		[]proxy.TranscodeMapping{explicit},
		true,
		false,
		true,
		transcodeCLIOptions{lossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
			transcode.FeatureToolSchemaStrictness: {},
		}}},
	)
	if err != nil {
		t.Fatalf("all flags: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("all flags: mappings = %d, want 3", len(all))
	}
	if all[0].ClientRoute != explicit.ClientRoute {
		t.Errorf("mappings[0] = %+v, want explicit route", all[0])
	}
	wantPresets := []struct {
		path     string
		client   transcode.ClientProtocol
		upstream transcode.UpstreamProtocol
	}{
		{"/v1/responses", transcode.ClientResponses, transcode.UpstreamChatCompletions},
		{"/v1/messages", transcode.ClientMessages, transcode.UpstreamResponses},
	}
	for i, want := range wantPresets {
		got := all[i+1]
		if got.ClientRoute.Path != want.path || got.ClientProtocol != want.client || got.UpstreamProtocol != want.upstream {
			t.Errorf("preset %d = %+v, want %s %s->%s", i, got, want.path, want.client, want.upstream)
		}
		if got.ClientRoute.Method != "POST" {
			t.Errorf("preset %d method = %q, want POST", i, got.ClientRoute.Method)
		}
	}

	withChat, err := buildTranscodeMappings(nil, false, true, false, transcodeCLIOptions{lossPolicy: transcode.StrictLossPolicy()})
	if err != nil {
		t.Fatalf("messages-chat: %v", err)
	}
	if len(withChat) != 1 || withChat[0].ClientRoute.Path != "/v1/messages" ||
		withChat[0].UpstreamProtocol != transcode.UpstreamChatCompletions {
		t.Errorf("messages-chat = %+v", withChat)
	}

	single, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{lossPolicy: transcode.StrictLossPolicy()})
	if err != nil {
		t.Fatalf("responses-chat: %v", err)
	}
	if len(single) != 1 || single[0].ClientRoute.Path != "/v1/responses" {
		t.Errorf("responses-chat = %+v", single)
	}
}

// TestBuildTranscodeMappingsDefaults verifies the sensible out-of-the-box
// defaults land on every CLI mapping.
func TestBuildTranscodeMappingsDefaults(t *testing.T) {
	mappings, err := buildTranscodeMappings(
		nil,
		true,
		true,
		false,
		transcodeCLIOptions{
			lossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
				transcode.FeatureImageInput: {},
			}},
			capabilities: transcode.ChatCapabilities{StopSequences: true},
			clientQuery:  map[string]struct{}{"foo": {}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 2 {
		t.Fatalf("mappings = %d, want 2", len(mappings))
	}
	for i, m := range mappings {
		cap := m.Mapping.ChatCapabilities
		// The default reasoning rendering is provider_reasoning_thinking:
		// provider reasoning renders as native thinking blocks; the text
		// mapping is the explicit opt-out.
		if !cap.ProviderReasoningThinking || !cap.ParallelToolCalls {
			t.Errorf("mapping %d capabilities = %+v, want the compatible core", i, cap)
		}
		if cap.ProviderReasoningText {
			t.Errorf("mapping %d: the text mapping must be off by default (thinking takes precedence and is the dictated default), got %+v", i, cap)
		}
		if cap.ReasoningEffort || cap.DeveloperRole {
			t.Errorf("mapping %d: fidelity-only capabilities must be opt-in, got %+v", i, cap)
		}
		if !cap.StopSequences {
			t.Errorf("mapping %d: CLI stop_sequences capability not merged", i)
		}
		if !m.Mapping.LossPolicy.Allows(transcode.FeatureReasoningSummary) ||
			!m.Mapping.LossPolicy.Allows(transcode.FeatureUsageCacheWriteUnknown) ||
			!m.Mapping.LossPolicy.Allows(transcode.FeatureAnthropicControls) {
			t.Errorf("mapping %d: default losses missing", i)
		}
		if !m.Mapping.LossPolicy.Allows(transcode.FeatureRequestReasoning) ||
			!m.Mapping.LossPolicy.Allows(transcode.FeatureDeveloperRole) {
			t.Errorf("mapping %d: compatibility-default losses missing", i)
		}
		// A real Messages client routinely carries both a top-level system
		// field and an inline system-role message, so the split system prompt
		// must be served by default: the join is content-lossless and the
		// decision is still recorded.
		if !m.Mapping.LossPolicy.Allows(transcode.FeatureMultipleSystemTurns) {
			t.Errorf("mapping %d: multiple_system_turns must be a default approval", i)
		}
		if !m.Mapping.LossPolicy.Allows(transcode.FeatureImageInput) {
			t.Errorf("mapping %d: CLI image_input loss not merged", i)
		}
		if _, ok := m.Mapping.AllowedClientQuery["beta"]; !ok {
			t.Errorf("mapping %d: default beta query not allowed", i)
		}
		if _, ok := m.Mapping.AllowedClientQuery["foo"]; !ok {
			t.Errorf("mapping %d: CLI query not merged", i)
		}
	}
}

// TestBuildTranscodeMappingsDefaultImageAndStopSequences pins the two
// flagship-client defaults and their withdrawal: with no capability flags
// image input and stop sequences are on; `!image_input` and
// `!stop_sequences` withdraw them.
func TestBuildTranscodeMappingsDefaultImageAndStopSequences(t *testing.T) {
	mappings, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	if cap := mappings[0].Mapping.ChatCapabilities; !cap.ImageInput || !cap.StopSequences {
		t.Fatalf("capabilities = %+v, want image_input and stop_sequences on by default", cap)
	}

	mappings, err = buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{
		negatedCapabilities: map[string]struct{}{"image_input": {}, "stop_sequences": {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cap := mappings[0].Mapping.ChatCapabilities; cap.ImageInput || cap.StopSequences {
		t.Fatalf("capabilities = %+v, want both withdrawn by negation", cap)
	}
}

// TestBuildTranscodeMappingsNegation proves `!name` negations withdraw the
// sensible defaults on every CLI mapping.
func TestBuildTranscodeMappingsNegation(t *testing.T) {
	mappings, err := buildTranscodeMappings(
		nil,
		true,
		true,
		false,
		transcodeCLIOptions{
			negatedCapabilities: map[string]struct{}{
				"provider_reasoning_text": {},
			},
			negatedQuery: map[string]struct{}{"beta": {}},
			negatedLosses: map[transcode.Feature]struct{}{
				transcode.FeatureBuiltinTools: {},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 2 {
		t.Fatalf("mappings = %d, want 2", len(mappings))
	}
	for i, m := range mappings {
		cap := m.Mapping.ChatCapabilities
		if cap.ProviderReasoningText {
			t.Errorf("mapping %d: !provider_reasoning_text did not withdraw the default", i)
		}
		if !cap.ParallelToolCalls {
			t.Errorf("mapping %d: unrelated default capabilities withdrawn: %+v", i, cap)
		}
		if cap.ReasoningEffort || cap.DeveloperRole {
			t.Errorf("mapping %d: opt-in capabilities must be off by default: %+v", i, cap)
		}
		if _, ok := m.Mapping.AllowedClientQuery["beta"]; ok {
			t.Errorf("mapping %d: !beta did not withdraw the default query", i)
		}
		if m.Mapping.LossPolicy.Allows(transcode.FeatureBuiltinTools) {
			t.Errorf("mapping %d: !builtin_tools did not withdraw the default loss", i)
		}
		if !m.Mapping.LossPolicy.Allows(transcode.FeatureReasoningSummary) ||
			!m.Mapping.LossPolicy.Allows(transcode.FeatureRequestReasoning) {
			t.Errorf("mapping %d: unrelated default losses withdrawn", i)
		}
	}

	mappings, err = buildTranscodeMappings(
		nil,
		true,
		false,
		false,
		transcodeCLIOptions{
			negatedCapabilities: map[string]struct{}{"parallel_tool_calls": {}},
			capabilities:        transcode.ChatCapabilities{StopSequences: true},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	cap := mappings[0].Mapping.ChatCapabilities
	if !cap.StopSequences {
		t.Fatal("explicit positive lost under an unrelated negation")
	}
	if cap.ParallelToolCalls {
		t.Fatal("negated default still present")
	}
}

// TestBuildTranscodeMappingsStrictDefaults proves -transcode-strict-defaults
// yields the blank-slate configuration.
func TestBuildTranscodeMappingsStrictDefaults(t *testing.T) {
	mappings, err := buildTranscodeMappings(
		nil,
		true,
		false,
		false,
		transcodeCLIOptions{
			strictDefaults: true,
			capabilities:   transcode.ChatCapabilities{ImageInput: true},
			clientQuery:    map[string]struct{}{"custom": {}},
			lossPolicy: transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
				transcode.FeatureTopK: {},
			}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	m := mappings[0].Mapping
	if m.ChatCapabilities.ReasoningEffort || m.ChatCapabilities.DeveloperRole ||
		m.ChatCapabilities.ProviderReasoningText || m.ChatCapabilities.ParallelToolCalls {
		t.Fatalf("capabilities = %+v, want blank slate", m.ChatCapabilities)
	}
	if !m.ChatCapabilities.ImageInput {
		t.Fatal("explicit positive capability lost under strict defaults")
	}
	if len(m.AllowedClientQuery) != 1 {
		t.Fatalf("allowed query = %v, want only the explicit custom", m.AllowedClientQuery)
	}
	if _, ok := m.AllowedClientQuery["custom"]; !ok {
		t.Fatal("explicit positive query lost under strict defaults")
	}
	if m.LossPolicy.Allows(transcode.FeatureReasoningSummary) ||
		m.LossPolicy.Allows(transcode.FeatureResponsesControls) ||
		m.LossPolicy.Allows(transcode.FeatureAnthropicControls) ||
		m.LossPolicy.Allows(transcode.FeatureBuiltinTools) {
		t.Fatalf("loss policy allows defaults, want blank slate")
	}
	if !m.LossPolicy.Allows(transcode.FeatureTopK) {
		t.Fatal("explicit positive loss lost under strict defaults")
	}
}

// TestBuildTranscodeMappingsMultiAgentPriming proves multi_agent_priming is off
// by default and turns on when specified in transcodeCLIOptions.
func TestBuildTranscodeMappingsMultiAgentPriming(t *testing.T) {
	// Off by default
	mappings, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	if mappings[0].Mapping.ChatCapabilities.MultiAgentPriming {
		t.Fatal("multi_agent_priming must be off by default")
	}

	// Enabled via capabilities
	mappings, err = buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{
		capabilities: transcode.ChatCapabilities{MultiAgentPriming: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !mappings[0].Mapping.ChatCapabilities.MultiAgentPriming {
		t.Fatal("multi_agent_priming was not merged when specified")
	}
}

// TestParseNegatedLosses verifies the -transcode-allow-loss values with
// `!name` negations.
func TestParseNegatedLosses(t *testing.T) {
	allowed, negated, err := parseNegatedLosses("top_k", "!builtin_tools", "image_input")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := allowed[transcode.FeatureTopK]; !ok {
		t.Fatal("top_k missing from positives")
	}
	if _, ok := allowed[transcode.FeatureImageInput]; !ok {
		t.Fatal("image_input missing from positives")
	}
	if _, ok := negated[transcode.FeatureBuiltinTools]; !ok {
		t.Fatal("builtin_tools missing from negations")
	}
	if _, ok := allowed[transcode.FeatureBuiltinTools]; ok {
		t.Fatal("negated name leaked into positives")
	}

	onlyNegatedAllowed, onlyNegated, err := parseNegatedLosses("!builtin_tools")
	if err != nil {
		t.Fatalf("parseNegatedLosses(!builtin_tools): %v", err)
	}
	if len(onlyNegatedAllowed) != 0 {
		t.Fatalf("onlyNegatedAllowed = %v, want empty", onlyNegatedAllowed)
	}
	if _, ok := onlyNegated[transcode.FeatureBuiltinTools]; !ok {
		t.Fatal("builtin_tools missing from onlyNegated")
	}

	if _, _, err := parseNegatedLosses("!bogus"); err == nil {
		t.Fatal("unknown negated loss accepted")
	} else if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("error = %v", err)
	}
	if _, _, err := parseNegatedLosses("top_k", "!top_k"); err == nil {
		t.Fatal("conflicting loss accepted")
	} else if !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("error = %v", err)
	}
	if _, _, err := parseNegatedLosses("!"); err == nil {
		t.Fatal("empty negation accepted")
	}
	if _, _, err := parseNegatedLosses("!all"); err == nil {
		t.Fatal("legacy broad negation accepted")
	}
}

// TestParseChatCapabilities verifies the -transcode-chat-capability vocabulary.
func TestParseChatCapabilities(t *testing.T) {
	cap, negated, err := parseChatCapabilities([]string{"reasoning_effort", "developer_role parallel_tool_calls"})
	if err != nil {
		t.Fatal(err)
	}
	if !cap.ReasoningEffort || !cap.DeveloperRole || !cap.ParallelToolCalls {
		t.Fatalf("capabilities = %+v", cap)
	}
	if cap.ImageInput || cap.StopSequences {
		t.Fatalf("capabilities = %+v, want untouched fields false", cap)
	}
	if len(negated) != 0 {
		t.Fatalf("negated = %v, want none", negated)
	}

	cap, negated, err = parseChatCapabilities([]string{"!reasoning_effort", "stop_sequences"})
	if err != nil {
		t.Fatal(err)
	}
	if cap.ReasoningEffort || !cap.StopSequences {
		t.Fatalf("capabilities = %+v", cap)
	}
	if _, ok := negated["reasoning_effort"]; !ok {
		t.Fatalf("negated = %v, want reasoning_effort", negated)
	}

	if _, _, err := parseChatCapabilities([]string{"bogus"}); err == nil {
		t.Fatal("unknown capability accepted")
	} else if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("error = %v", err)
	}
	if _, _, err := parseChatCapabilities([]string{"!bogus"}); err == nil {
		t.Fatal("unknown negated capability accepted")
	} else if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("error = %v", err)
	}
	if _, _, err := parseChatCapabilities([]string{"reasoning_effort", "!reasoning_effort"}); err == nil {
		t.Fatal("conflicting capability accepted")
	} else if !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("error = %v", err)
	}
	if _, _, err := parseChatCapabilities([]string{"all"}); err == nil {
		t.Fatal("broad legacy name accepted")
	}
	if _, _, err := parseChatCapabilities([]string{"!"}); err == nil {
		t.Fatal("empty negation accepted")
	}

	cap, negated, err = parseChatCapabilities([]string{"system_anywhere"})
	if err != nil {
		t.Fatal(err)
	}
	if !cap.SystemAnywhere {
		t.Fatalf("capabilities = %+v, want SystemAnywhere", cap)
	}
	if len(negated) != 0 {
		t.Fatalf("negated = %v, want none", negated)
	}
	cap, negated, err = parseChatCapabilities([]string{"!system_anywhere"})
	if err != nil {
		t.Fatal(err)
	}
	if cap.SystemAnywhere {
		t.Fatalf("capabilities = %+v, want SystemAnywhere unset", cap)
	}
	if _, ok := negated["system_anywhere"]; !ok {
		t.Fatalf("negated = %v, want system_anywhere", negated)
	}

	// tool_result_images is an independent granular capability: it enables
	// multipart image parts inside chat tool messages.
	cap, negated, err = parseChatCapabilities([]string{"tool_result_images"})
	if err != nil {
		t.Fatal(err)
	}
	if !cap.ToolResultImages {
		t.Fatalf("capabilities = %+v, want ToolResultImages", cap)
	}
	if cap.ImageInput {
		t.Fatalf("capabilities = %+v, tool_result_images must not imply image_input", cap)
	}
	if len(negated) != 0 {
		t.Fatalf("negated = %v, want none", negated)
	}
	cap, negated, err = parseChatCapabilities([]string{"!tool_result_images"})
	if err != nil {
		t.Fatal(err)
	}
	if cap.ToolResultImages {
		t.Fatalf("capabilities = %+v, want ToolResultImages unset", cap)
	}
	if _, ok := negated["tool_result_images"]; !ok {
		t.Fatalf("negated = %v, want tool_result_images", negated)
	}
}

// TestParseClientQuery verifies the -transcode-allow-client-query parsing.
func TestParseClientQuery(t *testing.T) {
	q, negated, err := parseClientQuery([]string{"beta", "api-version foo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q["beta"]; !ok {
		t.Fatal("beta missing")
	}
	if _, ok := q["api-version"]; !ok {
		t.Fatal("api-version missing")
	}
	if _, ok := q["foo"]; !ok {
		t.Fatal("foo missing")
	}
	if len(negated) != 0 {
		t.Fatalf("negated = %v, want none", negated)
	}

	q, negated, err = parseClientQuery([]string{"!beta", "extra"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q["beta"]; ok {
		t.Fatal("negated beta still in positives")
	}
	if _, ok := q["extra"]; !ok {
		t.Fatal("extra missing")
	}
	if _, ok := negated["beta"]; !ok {
		t.Fatalf("negated = %v, want beta", negated)
	}

	if _, _, err := parseClientQuery([]string{"beta", "!beta"}); err == nil {
		t.Fatal("conflicting query name accepted")
	}

	for _, bad := range []string{"a=b", "a&b", "a#b", "a?b"} {
		if _, _, err := parseClientQuery([]string{bad}); err == nil {
			t.Errorf("parseClientQuery(%q): want error", bad)
		}
	}
	if _, _, err := parseClientQuery([]string{"!a=b"}); err == nil {
		t.Error("parseClientQuery(!a=b): want error")
	}
	empty, negated, err := parseClientQuery([]string{" "})
	if err != nil || len(empty) != 0 || len(negated) != 0 {
		t.Fatalf("parseClientQuery(whitespace) = %v, %v; want empty sets", empty, err)
	}
}

// TestBuildTranscodeMappings_BothMessagesPresetsAllowed verifies enabling both Messages presets
// produces both UpstreamChatCompletions and UpstreamResponses mappings for POST /v1/messages.
func TestBuildTranscodeMappings_BothMessagesPresetsAllowed(t *testing.T) {
	mappings, err := buildTranscodeMappings(nil, false, true, true, transcodeCLIOptions{lossPolicy: transcode.StrictLossPolicy()})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(mappings) != 2 {
		t.Fatalf("mappings count = %d, want 2", len(mappings))
	}
	if mappings[0].Mapping.UpstreamProtocol != transcode.UpstreamChatCompletions {
		t.Errorf("mappings[0].UpstreamProtocol = %v, want %v", mappings[0].Mapping.UpstreamProtocol, transcode.UpstreamChatCompletions)
	}
	if mappings[1].Mapping.UpstreamProtocol != transcode.UpstreamResponses {
		t.Errorf("mappings[1].UpstreamProtocol = %v, want %v", mappings[1].Mapping.UpstreamProtocol, transcode.UpstreamResponses)
	}
}

// TestParseTranscodeModelMap verifies the -transcode-model parsing.
func TestParseTranscodeModelMap(t *testing.T) {
	empty, err := parseTranscodeModelMap(nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty.AllowIdentity != true {
		t.Fatal("empty map must allow identity")
	}

	models, err := parseTranscodeModelMap([]string{
		"claude-3=claude-3",
		"gpt-4o=gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	mapping, err := models.Resolve("claude-3")
	if err != nil {
		t.Fatal(err)
	}
	if mapping.UpstreamModel != "claude-3" || mapping.ClientResponseModel != "claude-3" {
		t.Fatalf("mapping = %+v", mapping)
	}
	mapping, err = models.Resolve("gpt-4o")
	if err != nil {
		t.Fatal(err)
	}
	if mapping.UpstreamModel != "gpt-4o-mini" {
		t.Fatalf("upstream model = %q", mapping.UpstreamModel)
	}

	for _, bad := range []string{"no-equals", "=x", "x="} {
		if _, err := parseTranscodeModelMap([]string{bad}); err == nil {
			t.Errorf("parseTranscodeModelMap(%q): want error", bad)
		}
	}
}

// TestParseTranscodeAuth verifies the auth CLI contract.
func TestParseTranscodeAuth(t *testing.T) {
	policy, err := parseTranscodeAuth("auto", "inbound", "", "2023-06-01")
	if err != nil {
		t.Fatal(err)
	}
	if policy.Mode != transcode.AuthAuto || !policy.Inbound || policy.AnthropicVersion != "2023-06-01" {
		t.Fatalf("policy = %+v", policy)
	}

	policy, err = parseTranscodeAuth("header", "env:UPSTREAM_KEY", "X-Upstream-Key", "")
	if err != nil {
		t.Fatal(err)
	}
	if policy.Mode != transcode.AuthCustomHeader || policy.Inbound || policy.CustomHeader != "X-Upstream-Key" {
		t.Fatalf("policy = %+v", policy)
	}
	if policy.Secret == nil {
		t.Fatal("secret source missing")
	}

	if _, err := parseTranscodeAuth("auto", "bogus", "", ""); err == nil {
		t.Fatal("expected invalid source rejection")
	}

	// AuthNone must NEVER enable inbound credential extraction or require secret resolution.
	nonePolicy, err := parseTranscodeAuth("none", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if nonePolicy.Mode != transcode.AuthNone || nonePolicy.Inbound || nonePolicy.Secret != nil {
		t.Fatalf("nonePolicy = %+v, want Mode=AuthNone, Inbound=false, Secret=nil", nonePolicy)
	}

	noneWithSource, err := parseTranscodeAuth("none", "env:UNSET_ENV_KEY", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if noneWithSource.Mode != transcode.AuthNone || noneWithSource.Inbound || noneWithSource.Secret != nil {
		t.Fatalf("noneWithSource = %+v, want Mode=AuthNone, Inbound=false, Secret=nil", noneWithSource)
	}
}

// TestParseTranscodeAuthExternalSignerRejectedAtStartup proves the CLI
// cannot configure an external signer.
func TestParseTranscodeAuthExternalSignerRejectedAtStartup(t *testing.T) {
	policy, err := parseTranscodeAuth("external-signer", "inbound", "", "")
	if err != nil {
		t.Fatal(err)
	}
	key, err := transcode.NewRouteKey(http.MethodPost, "/v1/responses")
	if err != nil {
		t.Fatal(err)
	}
	mapping := transcode.Mapping{
		ClientRoute:      key,
		ClientProtocol:   transcode.ClientResponses,
		UpstreamProtocol: transcode.UpstreamChatCompletions,
		UpstreamPath:     "/v1/chat/completions",
		Auth:             policy,
	}
	if err := mapping.Validate(); err == nil {
		t.Fatal("expected external-signer rejection without a signer")
	} else if !strings.Contains(err.Error(), "requires a signer") {
		t.Fatalf("error = %v", err)
	}
}

// TestBuildTranscodeMappingsAppliesLossPolicy proves the CLI loss policy is
// applied to every mapping.
func TestBuildTranscodeMappingsAppliesLossPolicy(t *testing.T) {
	policy := transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
		transcode.FeatureUsageUnknown: {},
	}}
	mappings, err := buildTranscodeMappings(nil, false, true, false, transcodeCLIOptions{lossPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d", len(mappings))
	}
	if !mappings[0].Mapping.LossPolicy.Allows(transcode.FeatureUsageUnknown) {
		t.Fatal("loss policy not applied to the mapping")
	}
	if mappings[0].Mapping.LossPolicy.Allows(transcode.FeatureToolSchemaStrictness) {
		t.Fatal("loss policy leaks unapproved features")
	}
}

func TestSubscriptionMetadataDefaultCanBeDenied(t *testing.T) {
	feature := transcode.FeatureResponsesMetadata
	if !mergedLossPolicy(transcode.StrictLossPolicy(), nil, false).Allows(feature) {
		t.Fatal("subscription metadata loss must be approved by default")
	}
	if mergedLossPolicy(transcode.StrictLossPolicy(), map[transcode.Feature]struct{}{feature: {}}, false).Allows(feature) {
		t.Fatal("explicit denial must withdraw subscription metadata loss")
	}
	if mergedLossPolicy(transcode.StrictLossPolicy(), nil, true).Allows(feature) {
		t.Fatal("strict defaults must not approve subscription metadata loss")
	}
}

// TestDefaultLossPolicyApprovesAnthropicToolChanges pins the availability
// decision for the mid-conversation tool-change blocks, on the same footing as
// previous_response_id above: they are ordinary claude-cli 2.x agentic traffic
// (a role:"system" message carrying tool_addition / tool_removal under the
// inline-tools beta), so a default deployment that refused them would fail the
// flagship client on every agentic turn. Approving the key is what makes the
// timing change an OBSERVABLE loss; it never restores a silent drop — without
// the approval, the conversion is a keyed refusal.
func TestDefaultLossPolicyApprovesAnthropicToolChanges(t *testing.T) {
	def := mergedLossPolicy(transcode.StrictLossPolicy(), nil, false)
	if !def.Allows(transcode.FeatureAnthropicToolChanges) {
		t.Fatal("the default loss policy must approve anthropic_tool_changes so claude-cli agentic traffic is served")
	}
	// Negation restores the strict refusal.
	negated := mergedLossPolicy(transcode.StrictLossPolicy(), map[transcode.Feature]struct{}{
		transcode.FeatureAnthropicToolChanges: {},
	}, false)
	if negated.Allows(transcode.FeatureAnthropicToolChanges) {
		t.Fatal("-transcode-allow-loss '!anthropic_tool_changes' must withdraw the default")
	}
}

// TestDefaultLossPolicyDecidesTheResponsesEnvelope pins the availability
// contract of the Responses request-envelope fields on a non-Responses target.
// The split is deliberate rather than incidental:
//
//   - previous_response_id is approved: continuity is opt-in (OFF by default),
//     so an unresolved reference — including a store MISS — is the ordinary
//     shape of a stateless deployment. Approving it is what makes the
//     documented "a miss degrades to the observable loss, never a failure"
//     contract true.
//   - responses_controls is approved, so the shared decision for a Responses
//     client's user and store fields (which Gemini and Messages cannot carry)
//     stays observable instead of refusing a request a previous build served.
//   - multiple_system_turns is approved, so a normal split-system request is
//     joined and served rather than refused.
//   - truncation, service_tier and top_logprobs are NOT approved: a default
//     deployment refuses a Responses request that asks for them on a target
//     that cannot honour them, where it previously dropped them silently. That
//     is a documented availability change, so it is pinned here — quietly
//     adding one of these keys to the defaults would silently restore the drop.
func TestDefaultLossPolicyDecidesTheResponsesEnvelope(t *testing.T) {
	def := mergedLossPolicy(transcode.StrictLossPolicy(), nil, false)

	for _, feature := range []transcode.Feature{
		transcode.FeaturePreviousResponseID,
		transcode.FeatureResponsesControls,
		transcode.FeatureMultipleSystemTurns,
	} {
		if !def.Allows(feature) {
			t.Fatalf("the default loss policy must approve %s", feature)
		}
	}

	for _, feature := range []transcode.Feature{
		transcode.FeatureRequestTruncation,
		transcode.FeatureRequestServiceTier,
		transcode.FeatureRequestTopLogprobs,
	} {
		if def.Allows(feature) {
			t.Fatalf("%s must NOT be approved by default: a default deployment refuses it rather than "+
				"silently dropping the field", feature)
		}
		// The same policy refuses it rather than recording a silent drop.
		var report transcode.ConversionReport
		err := report.Lose(def, feature, "request", "detail")
		if err == nil {
			t.Fatalf("a default policy recorded %s as an approved loss", feature)
		}
		if !strings.Contains(err.Error(), string(feature)) {
			t.Fatalf("err = %q, want it to name %s", err, feature)
		}
	}
}

// TestDefaultLossPolicyApprovesUndeclaredNamespaceReplay pins the default
// that keeps Codex auto-compaction requests served: the client declares no
// tools and asks for a handoff summary while replaying the thread's
// namespaced calls, so the qualifier cannot be mapped and the unowned bare
// child name is the only truthful rendering. The loss stays observable and
// deniable (!namespace_replay_undeclared); it is never silent.
func TestDefaultLossPolicyApprovesUndeclaredNamespaceReplay(t *testing.T) {
	def := mergedLossPolicy(transcode.StrictLossPolicy(), nil, false)
	if !def.Allows(transcode.FeatureNamespaceReplayUndeclared) {
		t.Fatal("the default loss policy must approve namespace_replay_undeclared")
	}

	strict := mergedLossPolicy(transcode.StrictLossPolicy(), nil, true)
	if strict.Allows(transcode.FeatureNamespaceReplayUndeclared) {
		t.Fatal("strict defaults must not approve namespace_replay_undeclared")
	}

	denied := mergedLossPolicy(
		transcode.StrictLossPolicy(),
		map[transcode.Feature]struct{}{transcode.FeatureNamespaceReplayUndeclared: {}},
		false,
	)
	if denied.Allows(transcode.FeatureNamespaceReplayUndeclared) {
		t.Fatal("!namespace_replay_undeclared must deny the default approval")
	}
}

// TestExplicitModelMapRejectsUnknownModel proves identity fallback applies
// only when no model mappings were supplied.
func TestExplicitModelMapRejectsUnknownModel(t *testing.T) {
	m, err := parseTranscodeModelMap([]string{"client-a=upstream-a"})
	if err != nil {
		t.Fatal(err)
	}
	if m.AllowIdentity {
		t.Fatal("explicit mapping must disable identity fallback")
	}
	if _, err := m.Resolve("client-a"); err != nil {
		t.Fatalf("mapped model rejected: %v", err)
	}
	if _, err := m.Resolve("unknown"); err == nil {
		t.Fatal("unknown model passed through an explicit mapping")
	}

	m, err = parseTranscodeModelMap(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !m.AllowIdentity {
		t.Fatal("no mappings must keep identity fallback")
	}
	if _, err := m.Resolve("anything"); err != nil {
		t.Fatalf("identity fallback failed: %v", err)
	}

	if _, err := parseTranscodeModelMap([]string{"a=b", "a=c"}); err == nil {
		t.Fatal("duplicate client model accepted")
	}
}

// TestPerProviderTranscodeRouteIsolation verifies that two providers can
// mount identical client routes without error, while duplicate routes within
// a single provider fail closed.
func TestPerProviderTranscodeRouteIsolation(t *testing.T) {
	// 1. Two providers with identical client route -> valid
	args := []string{
		"--provider=anthropic",
		"-upstream", "https://api.anthropic.com",
		"-prefix", "/anthropic",
		"-transcode-route", "responses@/v1/responses=chat-completions@/v1/chat/completions",
		"--provider=openai",
		"-upstream", "https://api.openai.com",
		"-prefix", "/openai",
		"-transcode-route", "responses@/v1/responses=chat-completions@/v1/chat/completions",
	}
	cfg, err := Parse(args)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}
	if len(cfg.Providers) != 2 {
		t.Fatalf("providers = %d, want 2", len(cfg.Providers))
	}
	for i, p := range cfg.Providers {
		if len(p.TranscodeMappings()) != 1 {
			t.Errorf("provider %d mappings = %d, want 1", i, len(p.TranscodeMappings()))
		}
	}

	// 2. Duplicate client route within a single provider -> fail closed
	badArgs := []string{
		"--provider=anthropic",
		"-upstream", "https://api.anthropic.com",
		"-prefix", "/anthropic",
		"-transcode-route", "responses@/v1/responses=chat-completions@/v1/chat/completions",
		"-transcode-responses-chat", // also maps POST /v1/responses
	}
	badCfg, err := Parse(badArgs)
	if err != nil {
		t.Fatalf("Parse badArgs: %v", err)
	}
	err = badCfg.ResolveAndValidate()
	if err == nil {
		t.Fatal("expected duplicate route rejection within single provider")
	}
	if !strings.Contains(err.Error(), "duplicate transcode mapping") {
		t.Fatalf("error = %v", err)
	}

	// 3. Canonically-equivalent client routes are duplicates too: the route
	// key is canonicalized, so /v1/responses and /v1/responses/ collide.
	canonicalArgs := []string{
		"--provider=anthropic",
		"-upstream", "https://api.anthropic.com",
		"-prefix", "/anthropic",
		"-transcode-route", "responses@/v1/responses=chat-completions@/v1/chat/completions",
		"-transcode-route", "responses@/v1/responses/=chat-completions@/v1/chat/completions",
	}
	canonicalCfg, err := Parse(canonicalArgs)
	if err != nil {
		t.Fatalf("Parse canonicalArgs: %v", err)
	}
	err = canonicalCfg.ResolveAndValidate()
	if err == nil {
		t.Fatal("expected canonical duplicate route rejection")
	}
	if !strings.Contains(err.Error(), "duplicate transcode mapping") {
		t.Fatalf("canonical error = %v", err)
	}
}

// TestFileSecretSourceBounded proves the secret file read is bounded at
// maxSecretFileBytes with one-byte overflow detection, and the file is
// re-read per request so atomic replacement rotates the credential.
func TestFileSecretSourceBounded(t *testing.T) {
	dir := t.TempDir()

	t.Run("oversized file rejected", func(t *testing.T) {
		path := dir + "/too-large"
		if err := os.WriteFile(path, []byte(strings.Repeat("k", maxSecretFileBytes+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		source := fileSecretSource(path)
		if _, err := source.Secret(context.Background()); err == nil {
			t.Fatal("oversized secret file accepted")
		} else if !strings.Contains(err.Error(), "byte bound") {
			t.Fatalf("err = %v, want the bound error", err)
		}
	})

	t.Run("at bound accepted and trimmed", func(t *testing.T) {
		path := dir + "/at-bound"
		content := strings.Repeat("k", maxSecretFileBytes)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		source := fileSecretSource(path)
		secret, err := source.Secret(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(secret) != maxSecretFileBytes {
			t.Fatalf("secret length = %d, want %d", len(secret), maxSecretFileBytes)
		}
	})

	t.Run("rotation without restart", func(t *testing.T) {
		path := dir + "/rotating"
		if err := os.WriteFile(path, []byte("first\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		source := fileSecretSource(path)
		if secret, _ := source.Secret(context.Background()); secret != "first" {
			t.Fatalf("secret = %q", secret)
		}
		replacement := dir + "/replacement"
		if err := os.WriteFile(replacement, []byte("second\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, path); err != nil {
			t.Fatal(err)
		}
		if secret, _ := source.Secret(context.Background()); secret != "second" {
			t.Fatalf("rotated secret = %q", secret)
		}
	})
}

// TestResolveAndValidate_TranscodeAuthInheritance verifies auth policy precedence:
// 1. Inherits provider auth policy when no per-route auth is declared.
// 2. Explicit -transcode-auth-source overrides provider auth policy.
// 3. Explicit -transcode-auth none overrides provider auth policy to AuthNone.
// 4. Unset or empty env var in -transcode-auth-source fails closed at ResolveAndValidate.
func TestResolveAndValidate_TranscodeAuthInheritance(t *testing.T) {
	t.Setenv("PROVIDER_SECRET", "provider-val")
	t.Setenv("ROUTE_SECRET", "route-val")
	t.Setenv("EMPTY_SECRET", "  ")

	// 1. Inherited provider auth
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-responses-chat",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		if len(mappings) != 1 {
			t.Fatalf("mappings = %d, want 1", len(mappings))
		}
		authP := mappings[0].Mapping.Auth
		if authP.Mode != transcode.AuthBearer {
			t.Errorf("auth mode = %q, want bearer", authP.Mode)
		}
		if authP.Secret == nil {
			t.Fatal("secret source is nil")
		}
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "provider-val" {
			t.Errorf("secret = %q, err = %v, want provider-val", sec, err)
		}
	}

	// 2. Explicit transcode auth override
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-responses-chat",
			"-transcode-auth-source", "env:ROUTE_SECRET",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		authP := mappings[0].Mapping.Auth
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "route-val" {
			t.Errorf("override secret = %q, err = %v, want route-val", sec, err)
		}
	}

	// 3. Explicit transcode auth none override
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-responses-chat",
			"-transcode-auth", "none",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		authP := mappings[0].Mapping.Auth
		if authP.Mode != transcode.AuthNone {
			t.Errorf("auth mode = %q, want none", authP.Mode)
		}
	}

	// 4. Unset env var fails closed at ResolveAndValidate
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-transcode-responses-chat",
			"-transcode-auth-source", "env:NONEXISTENT_KEY_XYZ",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		err = cfg.ResolveAndValidate()
		if err == nil {
			t.Fatal("expected unset env var to fail ResolveAndValidate")
		}
		if !strings.Contains(err.Error(), "NONEXISTENT_KEY_XYZ") {
			t.Fatalf("err = %v, want mentioning NONEXISTENT_KEY_XYZ", err)
		}
	}

	// 5. Empty env var fails closed at ResolveAndValidate
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-transcode-responses-chat",
			"-transcode-auth-source", "env:EMPTY_SECRET",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		err = cfg.ResolveAndValidate()
		if err == nil {
			t.Fatal("expected empty env var to fail ResolveAndValidate")
		}
		if !strings.Contains(err.Error(), "empty") {
			t.Fatalf("err = %v, want mentioning empty", err)
		}
	}
}

// TestResolveAndValidate_TranscodeAuthDefaultsDocumented pins the DOCUMENTED
// transcode auth contract (adjudicated fail-closed default): with no transcode auth
// flags the route inherits the provider auth when configured and strips to
// AuthNone otherwise — never auto/inbound; inbound credential forwarding and
// provider inheritance are both explicit opt-ins.
func TestResolveAndValidate_TranscodeAuthDefaultsDocumented(t *testing.T) {
	t.Setenv("PROVIDER_SECRET", "provider-val")

	// 1. No transcode auth flags + no provider auth -> AuthNone (strips)
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-transcode-responses-chat",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		authP := cfg.Providers[0].TranscodeMappings()[0].Mapping.Auth
		if authP.Mode != transcode.AuthNone || authP.Inbound || authP.Secret != nil {
			t.Fatalf("auth = %+v, want AuthNone without inbound or secret", authP)
		}
	}

	// 2. No transcode auth flags + provider auth -> inherits, not inbound
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-responses-chat",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		authP := cfg.Providers[0].TranscodeMappings()[0].Mapping.Auth
		if authP.Inbound {
			t.Fatal("implicit inheritance must not set Inbound (no client credential forwarding)")
		}
		if authP.Mode != transcode.AuthBearer {
			t.Fatalf("mode = %q, want bearer", authP.Mode)
		}
	}

	// 3. Explicit -transcode-auth-source inbound -> forwards the client credential
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-transcode-responses-chat",
			"-transcode-auth-source", "inbound",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		authP := cfg.Providers[0].TranscodeMappings()[0].Mapping.Auth
		if !authP.Inbound {
			t.Fatalf("auth = %+v, want Inbound=true", authP)
		}
	}

	// 4. Explicit -transcode-auth-source provider -> inherits provider auth
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-responses-chat",
			"-transcode-auth-source", "provider",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		authP := cfg.Providers[0].TranscodeMappings()[0].Mapping.Auth
		if authP.Inbound {
			t.Fatal("provider source must not set Inbound")
		}
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "provider-val" {
			t.Fatalf("secret = %q, err = %v, want provider-val", sec, err)
		}
	}

	// 5. -transcode-auth-source provider without provider auth -> startup error
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-transcode-responses-chat",
			"-transcode-auth-source", "provider",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		err = cfg.ResolveAndValidate()
		if err == nil {
			t.Fatal("expected error for provider source without provider auth")
		}
		if !strings.Contains(err.Error(), "-auth-source on the provider") {
			t.Fatalf("err = %v", err)
		}
	}

	// 6. -transcode-auth-source provider + -transcode-auth -> conflict
	{
		cfg, err := Parse([]string{
			"-upstream", "https://api.openai.com",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-responses-chat",
			"-transcode-auth-source", "provider",
			"-transcode-auth", "none",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		err = cfg.ResolveAndValidate()
		if err == nil {
			t.Fatal("expected conflict error for provider source with -transcode-auth")
		}
		if !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("err = %v", err)
		}
	}
}

// TestResolveAndValidate_BodyLimits_Propagation verifies that Provider.RetryMaxBodyMB
// propagates to each TranscodeMapping.BodyLimits.RetryReplayBytes where zero.
func TestResolveAndValidate_BodyLimits_Propagation(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-retry-max-body-mb", "2",
		"-transcode-responses-chat",
		"-transcode-messages-responses",
		"-transcode-allow-loss", "tool_schema_strictness",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) != 2 {
		t.Fatalf("mappings count = %d, want 2", len(mappings))
	}
	for i, m := range mappings {
		if got := m.BodyLimits.RetryReplayBytes; got != 2<<20 {
			t.Errorf("mapping %d (%s %s) RetryReplayBytes = %d, want %d", i, m.ClientRoute.Method, m.ClientRoute.Path, got, 2<<20)
		}
	}
}

// TestResolveAndValidate_FileSecretSource_RotationRequiresRestart proves that
// file: credentials are resolved once at startup and wrapped as static secrets,
// so in-place file modifications mid-run do not change the credential on either
// passthrough or transcoded routes without a restart.
func TestResolveAndValidate_FileSecretSource_RotationRequiresRestart(t *testing.T) {
	dir := t.TempDir()
	secretPath := dir + "/secret.key"
	if err := os.WriteFile(secretPath, []byte("initial-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-auth-source", "file:" + secretPath,
		"-transcode-responses-chat",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}

	// Overwrite the file on disk mid-run
	if err := os.WriteFile(secretPath, []byte("rotated-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Provider-level auth policy still returns initial-token
	provAuth := cfg.Providers[0].AuthPolicy()
	if provAuth == nil || provAuth.Secret == nil {
		t.Fatal("provider auth policy or secret source is nil")
	}
	provSec, err := provAuth.Secret.Secret(context.Background())
	if err != nil || provSec != "initial-token" {
		t.Fatalf("provider auth secret after file overwrite = %q, err = %v, want initial-token", provSec, err)
	}

	// 2. Inherited transcode route auth policy also still returns initial-token
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	tcSec, err := mappings[0].Mapping.Auth.Secret.Secret(context.Background())
	if err != nil || tcSec != "initial-token" {
		t.Fatalf("transcode auth secret after file overwrite = %q, err = %v, want initial-token", tcSec, err)
	}
}

// TestResolveAndValidate_TranscodeAuth_NoneWithUnsetEnvVar proves that setting
// -transcode-auth none skips secret resolution even if -transcode-auth-source specifies
// an unset environment variable.
func TestResolveAndValidate_TranscodeAuth_NoneWithUnsetEnvVar(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-responses-chat",
		"-transcode-auth", "none",
		"-transcode-auth-source", "env:DEFINITELY_UNSET_VAR_XYZ_123",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate with -transcode-auth none failed: %v", err)
	}
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	if mappings[0].Mapping.Auth.Mode != transcode.AuthNone {
		t.Errorf("auth mode = %q, want none", mappings[0].Mapping.Auth.Mode)
	}
	if mappings[0].Mapping.Auth.Inbound {
		t.Error("Inbound = true, want false")
	}
	if mappings[0].Mapping.Auth.Secret != nil {
		t.Error("Secret is not nil, want nil")
	}
}

// TestProvider_TranscodeMappings_DeepCopyIsIsolated verifies that mutating maps
// returned by Provider.TranscodeMappings() does not alter the provider's internal state.
func TestProvider_TranscodeMappings_DeepCopyIsIsolated(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-responses-chat",
		"-transcode-model", "client-m=upstream-m",
		"-transcode-profile", "scanner=client-m:high",
		"-transcode-allow-loss", "top_k",
		"-transcode-allow-client-query", "custom_param",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}

	// First copy
	m1 := cfg.Providers[0].TranscodeMappings()
	if len(m1) != 1 {
		t.Fatalf("m1 len = %d, want 1", len(m1))
	}

	// Mutate maps in m1
	m1[0].Mapping.ModelMap.Exact["mutated"] = transcode.ModelMapping{UpstreamModel: "hacked"}
	m1[0].Mapping.ProfileMap.Profiles["scanner"] = transcode.ProfileMapping{Model: "hacked", ReasoningTier: "low"}
	m1[0].Mapping.ProfileMap.Profiles["injected"] = transcode.ProfileMapping{Model: "hacked"}
	m1[0].Mapping.LossPolicy.Allowed[transcode.FeatureImageInput] = struct{}{}
	m1[0].Mapping.AllowedClientQuery["hacked_param"] = struct{}{}
	m1[0].Mapping.ConsumedClientQuery["hacked_param"] = struct{}{}

	// Second copy
	m2 := cfg.Providers[0].TranscodeMappings()
	if _, ok := m2[0].Mapping.ModelMap.Exact["mutated"]; ok {
		t.Error("mutation of ModelMap leaked into second copy")
	}
	scanner, ok := m2[0].Mapping.ProfileMap.Profiles["scanner"]
	if !ok {
		t.Fatal("scanner profile missing from second copy")
	}
	if scanner.Model != "client-m" || scanner.ReasoningTier != "high" {
		t.Errorf("mutation of ProfileMap leaked into second copy: scanner = %+v", scanner)
	}
	if _, ok := m2[0].Mapping.ProfileMap.Profiles["injected"]; ok {
		t.Error("insertion into ProfileMap leaked into second copy")
	}
	if _, ok := m2[0].Mapping.LossPolicy.Allowed[transcode.FeatureImageInput]; ok {
		t.Error("mutation of LossPolicy leaked into second copy")
	}
	if _, ok := m2[0].Mapping.AllowedClientQuery["hacked_param"]; ok {
		t.Error("mutation of AllowedClientQuery leaked into second copy")
	}
	if _, ok := m2[0].Mapping.ConsumedClientQuery["hacked_param"]; ok {
		t.Error("mutation of ConsumedClientQuery leaked into second copy")
	}
}

// TestProvider_TranscodeMappings_SubscriptionLiteModelsIsolated verifies the
// deep copy covers the subscription Lite model set, so a caller mutation never
// reaches live provider state.
func TestProvider_TranscodeMappings_SubscriptionLiteModelsIsolated(t *testing.T) {
	p := Provider{transcodeMappings: []proxy.TranscodeMapping{{
		SubscriptionLiteModels: map[string]struct{}{"lite-model": {}}}}}
	first := p.TranscodeMappings()
	first[0].Mapping.SubscriptionLiteModels["mutated"] = struct{}{}
	second := p.TranscodeMappings()
	if _, ok := second[0].Mapping.SubscriptionLiteModels["mutated"]; ok {
		t.Error("mutation of SubscriptionLiteModels leaked into second copy")
	}
}

// TestResolveAndValidate_Transcode_RetryReplayBytes_ZeroWhenRetriesDisabled proves
// that when RetryMax is 0, RetryReplayBytes remains 0 even if RetryMaxBodyMB is configured.
func TestResolveAndValidate_Transcode_RetryReplayBytes_ZeroWhenRetriesDisabled(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-retry", "0",
		"-retry-max-body-mb", "5",
		"-transcode-responses-chat",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	if got := mappings[0].BodyLimits.RetryReplayBytes; got != 0 {
		t.Errorf("RetryReplayBytes = %d, want 0 when retries disabled", got)
	}
}

// TestResolveAndValidate_TranscodeMaxBodyMB_DefaultsAndOverrides tests that
// transcode request and response memory limits default to 10 MiB out of the box
// and can be customized via flags.
func TestResolveAndValidate_TranscodeMaxBodyMB_DefaultsAndOverrides(t *testing.T) {
	// 1. Defaults: 10 MiB
	cfgDefault, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-responses-chat",
	})
	if err != nil {
		t.Fatalf("Parse (default): %v", err)
	}
	if err := cfgDefault.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate (default): %v", err)
	}
	pDefault := cfgDefault.Providers[0]
	if pDefault.TranscodeMaxRequestMB != 10 {
		t.Errorf("TranscodeMaxRequestMB default = %d, want 10", pDefault.TranscodeMaxRequestMB)
	}
	if pDefault.TranscodeMaxResponseMB != 10 {
		t.Errorf("TranscodeMaxResponseMB default = %d, want 10", pDefault.TranscodeMaxResponseMB)
	}
	mappingsDefault := pDefault.TranscodeMappings()
	if len(mappingsDefault) != 1 {
		t.Fatalf("mappingsDefault len = %d, want 1", len(mappingsDefault))
	}
	if got := mappingsDefault[0].BodyLimits.DecodedRequestBytes; got != 10<<20 {
		t.Errorf("DecodedRequestBytes = %d, want %d", got, 10<<20)
	}
	if got := mappingsDefault[0].BodyLimits.SuccessfulResponseBytes; got != 10<<20 {
		t.Errorf("SuccessfulResponseBytes = %d, want %d", got, 10<<20)
	}

	// 2. Custom overrides
	cfgCustom, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-responses-chat",
		"-transcode-max-request-mb", "25",
		"-transcode-max-response-mb", "40",
	})
	if err != nil {
		t.Fatalf("Parse (custom): %v", err)
	}
	if err := cfgCustom.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate (custom): %v", err)
	}
	pCustom := cfgCustom.Providers[0]
	mappingsCustom := pCustom.TranscodeMappings()
	if got := mappingsCustom[0].BodyLimits.DecodedRequestBytes; got != 25<<20 {
		t.Errorf("DecodedRequestBytes custom = %d, want %d", got, 25<<20)
	}
	if got := mappingsCustom[0].BodyLimits.SuccessfulResponseBytes; got != 40<<20 {
		t.Errorf("SuccessfulResponseBytes custom = %d, want %d", got, 40<<20)
	}

	// 3. Negative validation
	cfgNeg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-responses-chat",
		"-transcode-max-request-mb", "-1",
	})
	if err != nil {
		t.Fatalf("Parse (negative): %v", err)
	}
	if err := cfgNeg.ResolveAndValidate(); err == nil {
		t.Fatal("ResolveAndValidate with negative max-request-mb should fail")
	}
}

// TestResolveAndValidate_TranscodeAuth_InvalidModesAndCustomHeaders verifies
// that invalid auth modes and invalid/reserved custom header names fail startup
// validation.
func TestResolveAndValidate_TranscodeAuth_InvalidModesAndCustomHeaders(t *testing.T) {
	cases := []struct {
		name    string
		flags   []string
		wantErr string
	}{
		{
			name: "unknown_mode",
			flags: []string{
				"-upstream", "https://api.openai.com",
				"-transcode-responses-chat",
				"-transcode-auth", "bogus",
			},
			wantErr: "unknown auth mode",
		},
		{
			name: "colon_syntax_rejected",
			flags: []string{
				"-upstream", "https://api.openai.com",
				"-transcode-responses-chat",
				"-transcode-auth", "header:X-Custom-Key",
			},
			wantErr: "unknown auth mode",
		},
		{
			name: "header_mode_empty_header_name",
			flags: []string{
				"-upstream", "https://api.openai.com",
				"-transcode-responses-chat",
				"-transcode-auth", "header",
			},
			wantErr: "custom auth header is empty",
		},
		{
			name: "header_mode_invalid_header_name",
			flags: []string{
				"-upstream", "https://api.openai.com",
				"-transcode-responses-chat",
				"-transcode-auth", "header",
				"-transcode-auth-header", "Invalid Header Name",
			},
			wantErr: "not a valid HTTP field name",
		},
		{
			name: "header_mode_reserved_header_name",
			flags: []string{
				"-upstream", "https://api.openai.com",
				"-transcode-responses-chat",
				"-transcode-auth", "header",
				"-transcode-auth-header", "Authorization",
			},
			wantErr: "reserved by the proxy pipeline",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse(tc.flags)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = cfg.ResolveAndValidate()
			if err == nil {
				t.Fatal("ResolveAndValidate expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestParseNegatedLosses_AllCanonicalFeatures verifies that every canonical
// Feature can be passed positively or with '!' negation and is correctly mapped
// without silent drop.
func TestParseNegatedLosses_AllCanonicalFeatures(t *testing.T) {
	for _, feat := range transcode.RegisteredLossKeys() {
		name := string(feat)
		// Positive
		allowed, negated, err := parseNegatedLosses(name)
		if err != nil {
			t.Fatalf("parseNegatedLosses(%q): %v", name, err)
		}
		if _, ok := allowed[feat]; !ok {
			t.Errorf("feature %s was not added to allowed map", name)
		}
		if len(negated) != 0 {
			t.Errorf("expected empty negated map for positive feature %s", name)
		}

		// Negated
		negName := "!" + name
		allowed, negated, err = parseNegatedLosses(negName)
		if err != nil {
			t.Fatalf("parseNegatedLosses(%q): %v", negName, err)
		}
		if _, ok := negated[feat]; !ok {
			t.Errorf("feature %s was not added to negated map", name)
		}
		if len(allowed) != 0 {
			t.Errorf("expected empty allowed map for negated feature %s", name)
		}
	}
}

// TestResolveAndValidate_MessagesResponses_StrictDefaultsRequiresLoss verifies
// that -transcode-messages-responses under -transcode-strict-defaults demands
// explicit -transcode-allow-loss tool_schema_strictness.
func TestResolveAndValidate_MessagesResponses_StrictDefaultsRequiresLoss(t *testing.T) {
	// Without explicit loss approval under strict defaults -> fail
	cfgWithoutLoss, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-responses",
		"-transcode-strict-defaults",
	})
	if err != nil {
		t.Fatalf("Parse (without loss): %v", err)
	}
	if err := cfgWithoutLoss.ResolveAndValidate(); err == nil {
		t.Fatal("expected ResolveAndValidate to fail without tool_schema_strictness under strict defaults")
	} else if !strings.Contains(err.Error(), "tool_schema_strictness") {
		t.Errorf("expected error mentioning tool_schema_strictness, got: %v", err)
	}

	// With explicit loss approval -> pass
	cfgWithLoss, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-responses",
		"-transcode-strict-defaults",
		"-transcode-allow-loss", "tool_schema_strictness",
	})
	if err != nil {
		t.Fatalf("Parse (with loss): %v", err)
	}
	if err := cfgWithLoss.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate (with loss): %v", err)
	}
}

// TestResolveTranscodeContinuityFlags proves the opt-in continuity wiring:
// off by default (no store on mappings); enabled shares one store across
// the provider's mappings keyed by provider name; negative capacity/TTL
// fail validation.
func TestResolveTranscodeContinuityFlags(t *testing.T) {
	base := func() *Provider {
		return &Provider{
			Name:                   "test-provider",
			Upstream:               "https://upstream.example",
			TranscodeResponsesChat: true,
			TranscodeMessagesChat:  true,
		}
	}
	// Off by default: no store.
	off := base()
	if err := off.resolveTranscode(nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range off.transcodeMappings {
		if m.Continuity != nil {
			t.Fatal("continuity store set by default, want nil (stateless default)")
		}
	}
	// Enabled: one shared store, keyed by provider name.
	on := base()
	on.TranscodeContinuity = true
	on.TranscodeContinuityCap = 4
	if err := on.resolveTranscode(nil); err != nil {
		t.Fatal(err)
	}
	if len(on.transcodeMappings) != 2 {
		t.Fatalf("mappings = %d, want 2", len(on.transcodeMappings))
	}
	first := on.transcodeMappings[0].Continuity
	if first == nil {
		t.Fatal("enabled mapping has no store")
	}
	for _, m := range on.transcodeMappings {
		if m.Continuity != first {
			t.Fatal("mappings do not share one store")
		}
		if m.ContinuityKey != "test-provider" {
			t.Fatalf("key = %q, want provider name", m.ContinuityKey)
		}
	}
	if first.Capacity() != 4 {
		t.Fatalf("capacity = %d, want 4", first.Capacity())
	}
	// Distinct providers receive independent stores without cross-provider leakage.
	on2 := base()
	on2.Name = "second-provider"
	on2.TranscodeContinuity = true
	on2.TranscodeContinuityCap = 4
	if err := on2.resolveTranscode(nil); err != nil {
		t.Fatal(err)
	}
	second := on2.transcodeMappings[0].Continuity
	if second == nil {
		t.Fatal("second provider has no store")
	}
	if second == first {
		t.Fatal("distinct providers shared the same continuity store instance")
	}

	// Negative capacity rejected.
	neg := base()
	neg.TranscodeContinuity = true
	neg.TranscodeContinuityCap = -1
	if err := neg.resolveTranscode(nil); err == nil {
		t.Fatal("negative capacity accepted, want rejection")
	}
	// Negative TTL rejected.
	negTTL := base()
	negTTL.TranscodeContinuity = true
	negTTL.TranscodeContinuityTTL = -time.Second
	if err := negTTL.resolveTranscode(nil); err == nil {
		t.Fatal("negative TTL accepted, want rejection")
	}
}

// TestParseTranscodeProfiles verifies the -transcode-profile flag parsing:
// name=model:tier and name=model forms, duplicate rejection, and closed
// tier-vocabulary validation.
func TestParseTranscodeProfiles(t *testing.T) {
	empty, err := parseTranscodeProfiles(nil)
	if err != nil {
		t.Fatalf("empty: %v", err)
	}
	if len(empty.Profiles) != 0 {
		t.Errorf("empty profiles = %d, want 0", len(empty.Profiles))
	}

	profiles, err := parseTranscodeProfiles([]string{
		"scanner=gpt-4o-mini:low",
		"analyst=gpt-4o:high",
		"basic=gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(profiles.Profiles) != 3 {
		t.Fatalf("profiles = %d, want 3", len(profiles.Profiles))
	}
	scanner := profiles.Profiles["scanner"]
	if scanner.Model != "gpt-4o-mini" || scanner.ReasoningTier != "low" {
		t.Errorf("scanner = %+v, want model=gpt-4o-mini tier=low", scanner)
	}
	analyst := profiles.Profiles["analyst"]
	if analyst.Model != "gpt-4o" || analyst.ReasoningTier != "high" {
		t.Errorf("analyst = %+v, want model=gpt-4o tier=high", analyst)
	}
	basic := profiles.Profiles["basic"]
	if basic.Model != "gpt-4o-mini" || basic.ReasoningTier != "" {
		t.Errorf("basic = %+v, want model=gpt-4o-mini tier=''", basic)
	}

	for _, bad := range []string{
		"noequals",
		"=model",
		"name=",
		"name=model:",
		"name=:tier",
		"name=model:not-a-tier",
	} {
		if _, err := parseTranscodeProfiles([]string{bad}); err == nil {
			t.Errorf("parseTranscodeProfiles(%q): want error", bad)
		}
	}
	if _, err := parseTranscodeProfiles([]string{"a=m1", "a=m2"}); err == nil {
		t.Error("duplicate name: want error")
	}
}

// TestParseTranscodeProfilesAllTiers verifies every closed-vocabulary effort
// tier parses as a profile tier.
func TestParseTranscodeProfilesAllTiers(t *testing.T) {
	for _, tier := range transcode.ModelEfforts {
		profiles, err := parseTranscodeProfiles([]string{"p=m:" + tier})
		if err != nil {
			t.Errorf("tier %q: %v", tier, err)
			continue
		}
		if profiles.Profiles["p"].ReasoningTier != tier {
			t.Errorf("tier %q not preserved", tier)
		}
	}
}

// TestResolveAndValidate_SingleMountMultiDialect verifies that a single provider mount
// can simultaneously configure native routes for chat, messages, and responses alongside
// transcodes for responses-chat, messages-chat, and messages-responses without conflict.
func TestResolveAndValidate_SingleMountMultiDialect(t *testing.T) {
	t.Setenv("TEST_OPENCODE_TOKEN", "test-secret")
	args := []string{
		// The messages route carries two mappings, so dispatch needs each
		// model's upstream dialect; the global table is the only source of the
		// via= fact.
		"-model-table", "claude-opus@opencode-go=wire-opus;via=messages",
		"-model-table", "gpt-nano@opencode-go=wire-nano;via=responses",
		"-model-table", "deepseek-v3@opencode-go=wire-deepseek;via=chat",
		"--provider=opencode-go",
		"-upstream", "https://opencode.ai/zen/go",
		"--native-route=chat@/v1/chat/completions",
		"--native-route=messages@/v1/messages",
		"--native-route=responses@/v1/responses",
		"-transcode-responses-chat",
		"-transcode-messages-chat",
		"-transcode-messages-responses",
		"-auth-mode", "bearer",
		"-auth-source", "env:TEST_OPENCODE_TOKEN",
	}
	cfg, err := Parse(args)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v", err)
	}
	p := cfg.Providers[0]
	if len(p.NativeRoutes()) != 3 {
		t.Fatalf("native routes = %d, want 3", len(p.NativeRoutes()))
	}
	if len(p.TranscodeMappings()) != 3 {
		t.Fatalf("transcode mappings = %d, want 3", len(p.TranscodeMappings()))
	}
}

// TestResolveAndValidate_ExplicitMessagesResponsesRouteParity verifies the
// loss-policy parity between the preset and the explicit route spelling:
// both Messages->Responses forms validate out of the box with the same
// effective policy (the tool_schema_strictness injection is directional, not
// preset-specific), and both keep their operator escapes.
func TestResolveAndValidate_ExplicitMessagesResponsesRouteParity(t *testing.T) {
	base := []string{
		"--provider=opencode-go",
		"-upstream", "https://opencode.ai/zen/go",
		"-transcode-route", "messages@/v1/messages=responses@/v1/responses",
	}

	// Explicit route validates without extra flags, exactly like the preset.
	cfg, err := Parse(base)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate explicit messages-responses route: %v", err)
	}
	mappings := cfg.Providers[0].TranscodeMappings()
	if len(mappings) != 1 {
		t.Fatalf("mappings = %d, want 1", len(mappings))
	}
	if !mappings[0].LossPolicy.Allows(transcode.FeatureToolSchemaStrictness) {
		t.Error("explicit messages-responses route: effective policy does not allow tool_schema_strictness, want parity with the preset")
	}

	// The preset's effective policy allows it too.
	presetCfg, err := Parse([]string{
		"--provider=opencode-go",
		"-upstream", "https://opencode.ai/zen/go",
		"-transcode-messages-responses",
	})
	if err != nil {
		t.Fatalf("Parse preset: %v", err)
	}
	if err := presetCfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate preset: %v", err)
	}
	preset := presetCfg.Providers[0].TranscodeMappings()
	if len(preset) != 1 {
		t.Fatalf("preset mappings = %d, want 1", len(preset))
	}
	if !preset[0].LossPolicy.Allows(transcode.FeatureToolSchemaStrictness) {
		t.Error("preset messages-responses: effective policy does not allow tool_schema_strictness")
	}

	// Negation still rejects for both spellings.
	negatedArgs := append(append([]string{}, base...),
		"-transcode-allow-loss", "!tool_schema_strictness")
	negated, err := Parse(negatedArgs)
	if err != nil {
		t.Fatalf("Parse negated: %v", err)
	}
	if err := negated.ResolveAndValidate(); err == nil ||
		!strings.Contains(err.Error(), "tool_schema_strictness") {
		t.Errorf("negated explicit route: error = %v, want tool_schema_strictness rejection", err)
	}

	// Strict defaults still reject for both spellings.
	strict, err := Parse(append(append([]string{}, base...), "-transcode-strict-defaults"))
	if err != nil {
		t.Fatalf("Parse strict: %v", err)
	}
	if err := strict.ResolveAndValidate(); err == nil ||
		!strings.Contains(err.Error(), "tool_schema_strictness") {
		t.Errorf("strict explicit route: error = %v, want tool_schema_strictness rejection", err)
	}
}

// TestResolveAndValidate_SameRouteConflictingClientProtocols verifies that
// two mappings sharing one client route must agree on the client protocol:
// one route is one client dialect, and mixing two would parse requests and
// render errors in the wrong shape.
func TestResolveAndValidate_SameRouteConflictingClientProtocols(t *testing.T) {
	cfg, err := Parse([]string{
		"--provider=opencode-go",
		"-upstream", "https://opencode.ai/zen/go",
		"-transcode-route", "messages@/v1/messages=responses@/v1/responses",
		"-transcode-route", "responses@/v1/messages=chat-completions@/v1/chat/completions",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	err = cfg.ResolveAndValidate()
	if err == nil {
		t.Fatal("ResolveAndValidate: nil error, want conflicting client protocol rejection")
	}
	if !strings.Contains(err.Error(), "conflicting client protocols") {
		t.Errorf("error = %v, want conflicting client protocols", err)
	}
}

// TestResolveAndValidate_DuplicateErrorNamesUpstream verifies the duplicate
// (route, upstream) rejection identifies the exact collision by naming the
// upstream protocol, now that one client route may legitimately carry
// multiple mappings.
func TestResolveAndValidate_DuplicateErrorNamesUpstream(t *testing.T) {
	cfg, err := Parse([]string{
		"--provider=opencode-go",
		"-upstream", "https://opencode.ai/zen/go",
		"-transcode-route", "messages@/v1/messages=chat-completions@/v1/chat/completions",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	err = cfg.ResolveAndValidate()
	if err == nil {
		t.Fatal("ResolveAndValidate: nil error, want duplicate rejection")
	}
	if !strings.Contains(err.Error(), "chat-completions") {
		t.Errorf("error = %v, want it to name the duplicated upstream protocol", err)
	}
}

// TestResolveAndValidate_TranscodeAuthDialectAdaptation pins the dialect
// adaptation of INHERITED transcode auth: provider-policy inheritance —
// implicit or via -transcode-auth-source provider — adapts the mount's
// bearer/x-api-key spelling to each mapping's upstream dialect (an x-api-key
// mount transcoding to the OpenAI upstreams authenticates with Bearer, a
// bearer mount transcoding to Messages authenticates with X-Api-Key plus the
// default Anthropic version), while an explicit -transcode-auth-mode is
// applied verbatim and never second-guessed.
func TestResolveAndValidate_TranscodeAuthDialectAdaptation(t *testing.T) {
	t.Setenv("PROVIDER_SECRET", "provider-val")
	t.Setenv("ROUTE_SECRET", "route-val")

	// 1. Implicit inheritance from an x-api-key mount adapts per mapping:
	// messages->chat resolves with Bearer, not the mount's X-Api-Key.
	{
		cfg, err := Parse([]string{
			"--provider=opencode-go",
			"-upstream", "https://opencode.ai/zen/go",
			"-auth-mode", "x-api-key",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-messages-chat",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		if len(mappings) != 1 {
			t.Fatalf("mappings = %d, want 1", len(mappings))
		}
		authP := mappings[0].Mapping.Auth
		if authP.Mode != transcode.AuthBearer {
			t.Errorf("auth mode = %q, want bearer (mount is x-api-key, upstream dialect is chat)", authP.Mode)
		}
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "provider-val" {
			t.Errorf("secret = %q, err = %v, want provider-val", sec, err)
		}
	}

	// 2. Implicit inheritance from a bearer mount transcoding to an OpenAI
	// upstream stays bearer: the upstream dialect decides, and the Responses
	// upstream speaks bearer. (The bearer->x-api-key arm exists for an
	// UpstreamMessages target, which no transcode mapping can carry — it
	// is the native Messages path's adaptation — so from config the
	// adaptation only ever runs x-api-key -> bearer.)
	{
		cfg, err := Parse([]string{
			"--provider=opencode-go",
			"-upstream", "https://opencode.ai/zen/go",
			"-auth-mode", "bearer",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-messages-responses",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		if len(mappings) != 1 {
			t.Fatalf("mappings = %d, want 1", len(mappings))
		}
		authP := mappings[0].Mapping.Auth
		if authP.Mode != transcode.AuthBearer {
			t.Errorf("auth mode = %q, want bearer (upstream dialect is responses; no spurious adaptation)", authP.Mode)
		}
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "provider-val" {
			t.Errorf("secret = %q, err = %v, want provider-val", sec, err)
		}
	}

	// 3. Explicit -transcode-auth-mode x-api-key stays verbatim: the
	// operator's explicit spelling is authoritative, never adapted.
	{
		cfg, err := Parse([]string{
			"--provider=opencode-go",
			"-upstream", "https://opencode.ai/zen/go",
			"-auth-mode", "x-api-key",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-messages-chat",
			"-transcode-auth", "x-api-key",
			"-transcode-auth-source", "env:ROUTE_SECRET",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		authP := mappings[0].Mapping.Auth
		if authP.Mode != transcode.AuthXAPIKey {
			t.Errorf("auth mode = %q, want x-api-key (explicit mode is never adapted)", authP.Mode)
		}
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "route-val" {
			t.Errorf("secret = %q, err = %v, want route-val", sec, err)
		}
	}

	// 4. -transcode-auth-source provider inherits the adaptation.
	{
		cfg, err := Parse([]string{
			"--provider=opencode-go",
			"-upstream", "https://opencode.ai/zen/go",
			"-auth-mode", "x-api-key",
			"-auth-source", "env:PROVIDER_SECRET",
			"-transcode-messages-chat",
			"-transcode-auth-source", "provider",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := cfg.ResolveAndValidate(); err != nil {
			t.Fatalf("ResolveAndValidate: %v", err)
		}
		mappings := cfg.Providers[0].TranscodeMappings()
		authP := mappings[0].Mapping.Auth
		if authP.Mode != transcode.AuthBearer {
			t.Errorf("auth mode = %q, want bearer (provider-source inheritance adapts like implicit)", authP.Mode)
		}
		sec, err := authP.Secret.Secret(context.Background())
		if err != nil || sec != "provider-val" {
			t.Errorf("secret = %q, err = %v, want provider-val", sec, err)
		}
	}
}

// TestResolveAndValidate_MultiTargetRouteRequiresVia proves the dead
// configuration is refused at startup: a client route carrying two transcode
// mappings is dispatched by the request model's declared upstream dialect, and
// without any via= fact every target answers the same identity fallback, so
// the responses target can never be reached. The refusal names the flag that
// makes the route work.
func TestResolveAndValidate_MultiTargetRouteRequiresVia(t *testing.T) {
	// No via= fact at all: identity resolution reaches the chat fallback, but
	// no model can select the responses target.
	cfg, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-messages-chat",
		"-transcode-messages-responses",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	err = cfg.ResolveAndValidate()
	if err == nil {
		t.Fatal("ResolveAndValidate: nil error, want the unreachable-target rejection")
	}
	for _, want := range []string{"POST /v1/messages", "unreachable", "-model-table"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}

	// A via= entry for only ONE of the two protocols leaves the other target
	// unreachable: the check must name the missing dialect, not merely see
	// that some via exists.
	for _, tc := range []struct{ via, missing string }{
		{"chat", "responses"},
		{"responses", "chat"},
		{"messages", "chat or responses"},
	} {
		bad, err := Parse([]string{
			"-model-table", "s@example=wire;via=" + tc.via,
			"-upstream", "https://api.example.com",
			"-transcode-messages-chat",
			"-transcode-messages-responses",
		})
		if err != nil {
			t.Fatalf("via=%s: Parse: %v", tc.via, err)
		}
		err = bad.ResolveAndValidate()
		if err == nil {
			t.Errorf("via=%s: ResolveAndValidate = nil, want the %s target rejected as unreachable", tc.via, tc.missing)
			continue
		}
		if !strings.Contains(err.Error(), tc.missing) {
			t.Errorf("via=%s: error = %q, want it to name %q", tc.via, err, tc.missing)
		}
	}

	// A model selecting each protocol resolves.
	ok, err := Parse([]string{
		"-model-table", "c@example=chat-wire;via=chat",
		"-model-table", "r@example=resp-wire;via=responses",
		"-upstream", "https://api.example.com",
		"-transcode-messages-chat",
		"-transcode-messages-responses",
	})
	if err != nil {
		t.Fatalf("Parse with both vias: %v", err)
	}
	if err := ok.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate with both dialects: %v", err)
	}
	if n := len(ok.Providers[0].TranscodeMappings()); n != 2 {
		t.Fatalf("mappings = %d, want 2", n)
	}

	// A single mapping on the route is the operator's blanket serving choice
	// and needs no dialect fact.
	single, err := Parse([]string{
		"-upstream", "https://api.example.com",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatalf("Parse single: %v", err)
	}
	if err := single.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate single mapping: %v", err)
	}
}

// TestResolveAndValidate_MultiTargetChatFallbackIsReachable pins that the
// reachability check counts the dispatcher's chat-first fallback: a model with
// no declared dialect is served by the chat mapping, so "responses for the
// via=responses models, chat for the rest" is a working layout and must not be
// refused for lacking a via=chat entry.
func TestResolveAndValidate_MultiTargetChatFallbackIsReachable(t *testing.T) {
	cfg, err := Parse([]string{
		"-model-table", "r@example=resp-wire;via=responses",
		"-model-table", "c@example=chat-wire",
		"-upstream", "https://api.example.com",
		"-transcode-messages-chat",
		"-transcode-messages-responses",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatalf("ResolveAndValidate: %v (a via-less model reaches the chat fallback)", err)
	}
	if n := len(cfg.Providers[0].TranscodeMappings()); n != 2 {
		t.Fatalf("mappings = %d, want 2", n)
	}
}

// TestResolveAndValidate_MultiTargetRejectionIsDeterministic pins that when
// several routes leave a target unreachable, the refusal always names the
// first configured route, not whichever a map iteration happened to visit.
func TestResolveAndValidate_MultiTargetRejectionIsDeterministic(t *testing.T) {
	for i := range 32 {
		cfg, err := Parse([]string{
			"-upstream", "https://api.example.com",
			"-transcode-route", "messages@/a=chat-completions@/v1/chat/completions",
			"-transcode-route", "messages@/a=responses@/v1/responses",
			"-transcode-route", "messages@/b=chat-completions@/v1/chat/completions",
			"-transcode-route", "messages@/b=responses@/v1/responses",
		})
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		err = cfg.ResolveAndValidate()
		if err == nil {
			t.Fatal("ResolveAndValidate: nil error, want the unreachable responses target refused")
		}
		if !strings.Contains(err.Error(), "POST /a ") {
			t.Fatalf("run %d: error = %q, want the first configured route POST /a", i, err)
		}
	}
}

// TestDefaultLossPolicyRefusesAnthropicSafeguards pins the fail-closed
// default: no transcoded target can run the server-side classifier, so the
// request is refused in the field-path wording the client recognises (it then
// drops the field and classifies locally). An operator opts into the drop
// explicitly with -transcode-allow-loss anthropic_safeguards.
func TestDefaultLossPolicyRefusesAnthropicSafeguards(t *testing.T) {
	def := mergedLossPolicy(transcode.StrictLossPolicy(), nil, false)
	if def.Allows(transcode.FeatureAnthropicSafeguards) {
		t.Fatal("the default loss policy must refuse anthropic_safeguards so the client keeps its local classifier")
	}
	approved := mergedLossPolicy(transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{
		transcode.FeatureAnthropicSafeguards: {},
	}}, nil, false)
	if !approved.Allows(transcode.FeatureAnthropicSafeguards) {
		t.Fatal("-transcode-allow-loss anthropic_safeguards must approve the drop")
	}
}

// TestParseConsumedQuery verifies the -transcode-consume-client-query parsing:
// positive names only, split on commas and spaces.
func TestParseConsumedQuery(t *testing.T) {
	got, err := parseConsumedQuery([]string{"beta", "api-version,foo"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"beta", "api-version", "foo"} {
		if _, ok := got[name]; !ok {
			t.Fatalf("consumed = %v, want %s", got, name)
		}
	}
	if _, err := parseConsumedQuery([]string{"!beta"}); err == nil {
		t.Fatal("negation accepted: consumption is explicit and !name belongs to -transcode-allow-client-query")
	}
	if _, err := parseConsumedQuery([]string{"a=b"}); err == nil {
		t.Fatal("invalid query name accepted")
	}
}
