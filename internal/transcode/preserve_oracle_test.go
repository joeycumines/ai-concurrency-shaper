package transcode

import (
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification/preserve"
)

func toPreserveReport(r ConversionReport) []preserve.ReportEntry {
	out := make([]preserve.ReportEntry, 0, len(r.Losses))
	for _, l := range r.Losses {
		out = append(out, preserve.ReportEntry{
			Feature: string(l.Feature),
			Path:    l.Path,
			Note:    l.Kind == NoteRecord,
		})
	}
	return out
}

func TestPreserveOracleAllDirections(t *testing.T) {
	allAllowed := LossPolicy{Allowed: map[Feature]struct{}{}}
	for _, e := range lossRegistry {
		allAllowed.Allowed[e.Key] = struct{}{}
	}
	caps := ChatCapabilities{ParallelToolCalls: true, ImageInput: true, StructuredOutputs: true, StopSequences: true}

	msgSrc := []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 64,
		"system": "sys-alpha",
		"stop_sequences": ["STOP_NOW"],
		"messages": [
			{"role": "user", "content": "user-first"},
			{"role": "assistant", "content": [
				{"type": "text", "text": "calling"},
				{"type": "tool_use", "id": "call_1", "name": "lookup", "input": {"k": "v"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_1", "is_error": true, "content": "boom"}
			]},
			{"role": "user", "content": "user-final"}
		],
		"tools": [
			{"name": "lookup", "input_schema": {"type": "object", "properties": {"k": {"type": "string"}}}}
		],
		"tool_choice": {"type": "tool", "name": "lookup"}
	}`)

	respSrc := []byte(`{
		"model": "gpt-5",
		"max_output_tokens": 64,
		"instructions": "sys-beta",
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "user-one"}]},
			{"type": "function_call", "call_id": "call_2", "name": "lookup", "arguments": "{\"k\":\"v\"}"},
			{"type": "function_call_output", "call_id": "call_2", "output": "ok"},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "user-two"}]}
		],
		"tools": [
			{"type": "function", "name": "lookup", "strict": false, "parameters": {"type": "object"}}
		],
		"tool_choice": {"type": "function", "name": "lookup"}
	}`)

	gemSrc := []byte(`{
		"systemInstruction": {"parts": [{"text": "sys-gamma"}]},
		"generationConfig": {"maxOutputTokens": 64, "stopSequences": ["END_G"]},
		"contents": [
			{"role": "user", "parts": [{"text": "gem-first"}]},
			{"role": "model", "parts": [{"functionCall": {"id": "fc_1", "name": "lookup", "args": {"k": "v"}}}]},
			{"role": "user", "parts": [{"functionResponse": {"id": "fc_1", "name": "lookup", "response": {"output": "ok"}}}]},
			{"role": "user", "parts": [{"text": "gem-final"}]}
		],
		"tools": [{"functionDeclarations": [{"name": "lookup", "parameters": {"type": "OBJECT"}}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "ANY", "allowedFunctionNames": ["lookup"]}}
	}`)

	type dirCase struct {
		name string
		srcD preserve.Dialect
		dstD preserve.Dialect
		src  []byte
		conv preserve.ConvertFunc
	}

	ctx := func() *ExchangeContext { return &ExchangeContext{UpstreamModel: "up-m", LossPolicy: allAllowed} }

	cases := []dirCase{
		{
			name: "messages_to_chat", srcD: preserve.DialectMessages, dstD: preserve.DialectChat, src: msgSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, err := DecodeMessagesRequest(in, allAllowed)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderChatRequest(dec.Request, ctx(), caps)
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "messages_to_responses", srcD: preserve.DialectMessages, dstD: preserve.DialectResponses, src: msgSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, err := DecodeMessagesRequest(in, allAllowed)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderResponsesRequest(dec.Request, ctx())
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "messages_to_gemini", srcD: preserve.DialectMessages, dstD: preserve.DialectGemini, src: msgSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, err := DecodeMessagesRequest(in, allAllowed)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderGeminiRequest(dec.Request, ctx())
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "responses_to_chat", srcD: preserve.DialectResponses, dstD: preserve.DialectChat, src: respSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, _, err := DecodeResponsesRequest(in, allAllowed)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderChatRequest(dec.Request, ctx(), caps)
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "responses_to_gemini", srcD: preserve.DialectResponses, dstD: preserve.DialectGemini, src: respSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, _, err := DecodeResponsesRequest(in, allAllowed)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderGeminiRequest(dec.Request, ctx())
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "gemini_to_chat", srcD: preserve.DialectGemini, dstD: preserve.DialectChat, src: gemSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, _, err := DecodeGeminiRequest(in, allAllowed, UpstreamChatCompletions)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderChatRequest(dec.Request, ctx(), caps)
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "gemini_to_responses", srcD: preserve.DialectGemini, dstD: preserve.DialectResponses, src: gemSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, _, err := DecodeGeminiRequest(in, allAllowed, UpstreamResponses)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderResponsesRequest(dec.Request, ctx())
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
		{
			name: "gemini_to_messages", srcD: preserve.DialectGemini, dstD: preserve.DialectMessages, src: gemSrc,
			conv: func(in []byte) ([]byte, []preserve.ReportEntry, error) {
				dec, _, err := DecodeGeminiRequest(in, allAllowed, UpstreamMessages)
				if err != nil {
					return nil, nil, err
				}
				out, rep, err := RenderMessagesRequest(dec.Request, ctx())
				return out, append(toPreserveReport(dec.Report), toPreserveReport(rep)...), err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst, rep, err := tc.conv(tc.src)
			if err != nil {
				t.Fatalf("convert failed: %v", err)
			}
			findings, err := preserve.CheckRequest(tc.srcD, tc.dstD, tc.src, dst, rep)
			if err != nil {
				t.Fatalf("CheckRequest: %v", err)
			}
			if len(findings) > 0 {
				t.Errorf("preservation findings: %+v\ndst=%s", findings, dst)
			}
			obs, err := preserve.CheckLeafObservability(tc.src, tc.conv)
			if err != nil {
				t.Fatalf("CheckLeafObservability: %v", err)
			}
			if len(obs) > 0 {
				t.Errorf("insensitive leaves: %+v", obs)
			}
			ord, err := preserve.CheckSiblingOrder(tc.src, tc.conv)
			if err != nil {
				t.Fatalf("CheckSiblingOrder: %v", err)
			}
			if len(ord) > 0 {
				t.Errorf("order-insensitive siblings: %+v", ord)
			}
		})
	}
}
