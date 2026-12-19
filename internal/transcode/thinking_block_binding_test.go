package transcode

// thinking.block_binding: the wire union arm, its canonical carry, native
// rendering, the provider flag fallback, and the merged Anthropic-Beta header.

import (
	"net/http"
	"strings"
	"testing"
)

// bindingRequest builds a Messages request body with the given thinking object.
func bindingRequest(thinking string) []byte {
	return []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"thinking":` + thinking + `}`)
}

// TestThinkingBlockBindingDecode proves block_binding is accepted only on the
// enabled and adaptive arms, with its closed enum.
func TestThinkingBlockBindingDecode(t *testing.T) {
	for name, tc := range map[string]struct {
		thinking string
		want     string
	}{
		"enabled":  {`{"type":"enabled","budget_tokens":1024,"block_binding":{"prefix_mismatch_behavior":"drop_block"}}`, "drop_block"},
		"adaptive": {`{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}`, "error"},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := DecodeMessagesRequest(bindingRequest(tc.thinking), StrictLossPolicy())
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if result.Request.Thinking == nil || result.Request.Thinking.BlockBinding != tc.want {
				t.Fatalf("thinking = %+v, want block_binding %q", result.Request.Thinking, tc.want)
			}
		})
	}
	for name, thinking := range map[string]string{
		"disabled":      `{"type":"disabled","block_binding":{"prefix_mismatch_behavior":"error"}}`,
		"between_tools": `{"type":"between_tools","block_binding":{"prefix_mismatch_behavior":"error"}}`,
		"bad enum":      `{"type":"enabled","budget_tokens":1024,"block_binding":{"prefix_mismatch_behavior":"ignore"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeMessagesRequest(bindingRequest(thinking), StrictLossPolicy()); err == nil {
				t.Fatalf("%s was accepted", thinking)
			}
		})
	}
}

// TestRenderMessagesBlockBinding proves the native render emits block_binding
// (client value first, provider flag fallback) and records the beta.
func TestRenderMessagesBlockBinding(t *testing.T) {
	client := func() CanonicalRequest {
		result, err := DecodeMessagesRequest(bindingRequest(`{"type":"enabled","budget_tokens":1024,"block_binding":{"prefix_mismatch_behavior":"drop_block"}}`), StrictLossPolicy())
		if err != nil {
			t.Fatal(err)
		}
		return result.Request
	}
	plain := func() CanonicalRequest {
		result, err := DecodeMessagesRequest(bindingRequest(`{"type":"enabled","budget_tokens":1024}`), StrictLossPolicy())
		if err != nil {
			t.Fatal(err)
		}
		return result.Request
	}
	for name, tc := range map[string]struct {
		request  CanonicalRequest
		flag     string
		want     string
		rendered bool
	}{
		"client value":          {client(), "error", "drop_block", true},
		"provider flag":         {plain(), "drop_block", "drop_block", true},
		"off stays absent":      {plain(), "", "", false},
		"flag off stays absent": {plain(), "off", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			context := testExchangeContext()
			context.AnthropicBlockBinding = tc.flag
			rendered, _, err := RenderMessagesRequest(tc.request, context)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			carries := strings.Contains(string(rendered), `"block_binding"`)
			if carries != tc.rendered {
				t.Fatalf("block_binding rendered = %v, want %v: %s", carries, tc.rendered, rendered)
			}
			if tc.rendered && !strings.Contains(string(rendered), `"prefix_mismatch_behavior":"`+tc.want+`"`) {
				t.Fatalf("rendered binding = %s, want %q", rendered, tc.want)
			}
			beta := strings.Contains(strings.Join(context.UpstreamAnthropicBetas, ","), anthropicThinkingBindingBeta)
			if beta != tc.rendered {
				t.Fatalf("beta recorded = %v, want %v", beta, tc.rendered)
			}
		})
	}
}

// TestThinkingBlockBindingLossOnOtherTargets proves every non-Messages target
// records the reasoning loss instead of dropping the control silently.
func TestThinkingBlockBindingLossOnOtherTargets(t *testing.T) {
	result, err := DecodeMessagesRequest(bindingRequest(`{"type":"enabled","budget_tokens":1024,"block_binding":{"prefix_mismatch_behavior":"drop_block"}}`), StrictLossPolicy())
	if err != nil {
		t.Fatal(err)
	}
	context := testExchangeContext()
	context.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{FeatureRequestReasoning: {}}}
	for name, render := range map[string]func(CanonicalRequest, *ExchangeContext) ([]byte, ConversionReport, error){
		"chat": func(r CanonicalRequest, c *ExchangeContext) ([]byte, ConversionReport, error) {
			return RenderChatRequest(r, c, ChatCapabilities{})
		},
		"responses": RenderResponsesRequest,
		"gemini":    RenderGeminiRequest,
	} {
		t.Run(name, func(t *testing.T) {
			_, report, err := render(result.Request, context)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if !reportHasAt(report, FeatureRequestReasoning, "thinking.block_binding") {
				t.Fatalf("report = %+v, want the block-binding decision", report.Losses)
			}
		})
	}
}

// TestMergeAnthropicBetas proves the header merge splits, trims, appends, and
// deduplicates while preserving first occurrence.
func TestMergeAnthropicBetas(t *testing.T) {
	header := http.Header{}
	header.Add("Anthropic-Beta", "existing-beta, second-beta")
	header.Add("Anthropic-Beta", "third-beta")
	mergeAnthropicBetas(header, []string{"second-beta", "thinking-binding-controls-2026-08-01"})
	values := header.Values("Anthropic-Beta")
	if len(values) != 1 {
		t.Fatalf("header values = %v, want one merged value", values)
	}
	want := "existing-beta,second-beta,third-beta,thinking-binding-controls-2026-08-01"
	if values[0] != want {
		t.Fatalf("merged = %q, want %q", values[0], want)
	}
	// Nothing to merge leaves the header untouched.
	header2 := http.Header{}
	header2.Set("Anthropic-Beta", "keep")
	mergeAnthropicBetas(header2, nil)
	if got := header2.Get("Anthropic-Beta"); got != "keep" {
		t.Fatalf("header changed without exchange betas: %q", got)
	}
}
