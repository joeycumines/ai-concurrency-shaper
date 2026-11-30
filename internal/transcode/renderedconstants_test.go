package transcode

import (
	"encoding/json"
	"strings"
	"testing"
)

func collectJSONStrings(v any, out map[string]bool) {
	switch val := v.(type) {
	case string:
		out[val] = true
	case []any:
		for _, item := range val {
			collectJSONStrings(item, out)
		}
	case map[string]any:
		for _, item := range val {
			collectJSONStrings(item, out)
		}
	}
}

func TestRenderedRequestsContainOnlyClientStringsOrDeclaredConstants(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}

	srcMessages := []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 64,
		"system": "sys-alpha",
		"messages": [
			{"role": "user", "content": "user-beta"},
			{"role": "assistant", "content": "asst-gamma"},
			{"role": "user", "content": "user-delta"}
		],
		"tools": [
			{"name": "tool_eps", "input_schema": {"type": "object", "properties": {"p": {"type": "string"}}}}
		]
	}`)
	var srcObj any
	if err := json.Unmarshal(srcMessages, &srcObj); err != nil {
		t.Fatal(err)
	}
	clientStrings := map[string]bool{"upstream-zeta": true}
	collectJSONStrings(srcObj, clientStrings)

	dec, err := DecodeMessagesRequest(srcMessages, allAllowed)
	if err != nil {
		t.Fatal(err)
	}
	ctx := &ExchangeContext{UpstreamModel: "upstream-zeta", LossPolicy: allAllowed}

	targets := map[string]func() ([]byte, ConversionReport, error){
		"chat":      func() ([]byte, ConversionReport, error) { return RenderChatRequest(dec.Request, ctx, ChatCapabilities{}) },
		"responses": func() ([]byte, ConversionReport, error) { return RenderResponsesRequest(dec.Request, ctx) },
		"gemini":    func() ([]byte, ConversionReport, error) { return RenderGeminiRequest(dec.Request, ctx) },
	}
	for name, render := range targets {
		t.Run(name, func(t *testing.T) {
			out, _, err := render()
			if err != nil {
				t.Fatal(err)
			}
			var outObj any
			if err := json.Unmarshal(out, &outObj); err != nil {
				t.Fatal(err)
			}
			emitted := map[string]bool{}
			collectJSONStrings(outObj, emitted)
			for s := range emitted {
				if clientStrings[s] {
					continue
				}
				if _, ok := RenderedRequestConstants[s]; ok {
					continue
				}
				// Data URLs or prefixed IDs derived from client values are allowed only if
				// they carry a declared constant; an empty invented string like "" is a bug.
				if strings.HasPrefix(s, "fc_") || strings.HasPrefix(s, "msg_") {
					continue
				}
				t.Errorf("%s rendered undeclared string %q not sent by client (body: %s)", name, s, out)
			}
		})
	}
}
