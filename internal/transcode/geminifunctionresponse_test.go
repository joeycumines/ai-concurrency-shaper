package transcode

import (
	"fmt"
	"strings"
	"testing"
)

// geminiToolResult is the conversation antigravity sends after a tool returned
// a file: an earlier shaper refused functionResponse.parts and ended the agent.
func geminiToolResult(response, parts string) string {
	return `{"contents":[` +
		`{"role":"user","parts":[{"text":"look"}]},` +
		`{"role":"model","parts":[{"functionCall":{"id":"c1","name":"view_file","args":{"p":"a.png"}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"view_file","response":` + response + `,"parts":` + parts + `}}]}]}`
}

func fileResultPolicy() LossPolicy {
	return LossPolicy{Allowed: map[Feature]struct{}{
		FeatureToolResultMultimodalContent: {},
		FeatureToolResultJSONEnvelope:      {},
		FeatureGeminiPartMetadata:          {},
	}}
}

func TestGeminiFunctionResponsePartsReachEveryUpstream(t *testing.T) {
	body := `{"generationConfig":{"maxOutputTokens":64},` + geminiToolResult(`{"output":"see image"}`, `[{"inlineData":{"mimeType":"image/png","data":"aWJn","displayName":"a.png"}}]`)[1:]
	context := testStreamContext()
	context.LossPolicy = fileResultPolicy()
	for _, tc := range []struct {
		name   string
		target UpstreamProtocol
		render func(CanonicalRequest) ([]byte, ConversionReport, error)
		want   []string
	}{
		{"chat", UpstreamChatCompletions, func(r CanonicalRequest) ([]byte, ConversionReport, error) {
			return RenderChatRequest(r, context, ChatCapabilities{ImageInput: true, ToolResultImages: true})
		}, []string{`"tool_call_id":"c1"`, `data:image/png;base64,aWJn`}},
		{"chat without tool images", UpstreamChatCompletions, func(r CanonicalRequest) ([]byte, ConversionReport, error) {
			return RenderChatRequest(r, context, ChatCapabilities{ImageInput: true})
		}, []string{`"tool_call_id":"c1"`, `aWJn`}},
		{"responses", UpstreamResponses, func(r CanonicalRequest) ([]byte, ConversionReport, error) {
			return RenderResponsesRequest(r, context)
		}, []string{`"call_id":"c1"`, `"type":"input_image"`, `data:image/png;base64,aWJn`}},
		{"messages", UpstreamMessages, func(r CanonicalRequest) ([]byte, ConversionReport, error) {
			return RenderMessagesRequest(r, context)
		}, []string{`"tool_use_id":"c1"`, `"media_type":"image/png"`, `"data":"aWJn"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, _, err := DecodeGeminiRequest([]byte(body), fileResultPolicy(), tc.target)
			if err != nil {
				t.Fatal(err)
			}
			raw, _, err := tc.render(decoded.Request)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range append(tc.want, "see image") {
				if !strings.Contains(string(raw), want) {
					t.Errorf("no %s in %s", want, raw)
				}
			}
		})
	}
}

func TestGeminiFunctionResponsePartDecisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		parts    string
		want     string // %v of the canonical parts
		err      string
		feature  Feature
		strict   string // the strict policy's refusal
	}{
		{
			name: "text bytes become text", response: `{"output":"o"}`,
			parts: `[{"inlineData":{"mimeType":"text/plain; charset=utf-8","data":"aGk="}}]`,
			want:  "[{o} {hi}]", feature: FeatureGeminiInlineText,
		},
		{
			name: "document", response: `{"output":"o"}`,
			parts: `[{"inlineData":{"mimeType":"application/pdf","data":"aGk=","displayName":"a.pdf"}}]`,
			want:  "[{o} {application/pdf  aGk=  a.pdf}]",
		},
		{
			name: "referenced media keeps its name", response: `{"shots":[{"$ref":"a.png"}]}`,
			parts: `[{"inlineData":{"mimeType":"image/png","data":"aQ==","displayName":"b.png"}},{"inlineData":{"mimeType":"image/png","data":"ag==","displayName":"a.png"}}]`,
			want:  `[{{"shots":[{"$ref":"a.png"}]}} {image/png  aQ== } {a.png:} {image/png  ag== }]`,
		},
		{
			name: "media without a portable form", response: `{"output":"o"}`,
			parts: `[{"inlineData":{"mimeType":"audio/wav","data":"aQ=="}}]`,
			want:  "[{o} {[audio/wav content not forwarded]}]", feature: FeatureToolResultMultimodalContent, strict: "tool_result_multimodal_content",
		},
		{
			name: "file reference", response: `{"output":"o"}`,
			parts: `[{"fileData":{"mimeType":"video/mp4","fileUri":"https://x/files/1"}}]`,
			want:  "[{o} {[video/mp4 content not forwarded]}]", feature: FeatureToolResultMultimodalContent, strict: "tool_result_multimodal_content",
		},
		{
			name: "media settings", response: `{"output":"o"}`,
			parts: `[{"inlineData":{"mimeType":"image/png","data":"aQ=="},"mediaResolution":{"level":"MEDIA_RESOLUTION_LOW"}}]`,
			want:  "[{o} {image/png  aQ== }]", feature: FeatureGeminiPartMetadata, strict: "gemini_part_metadata",
		},
		{name: "invalid text", response: `{}`, parts: `[{"inlineData":{"mimeType":"text/plain","data":"/w=="}}]`, err: "not base64 of UTF-8 text"},
		{name: "mixed case text with params", response: `{"output":"o"}`, parts: `[{"inlineData":{"mimeType":"Text/Plain ; charset=utf-8","data":"aGk="}}]`, want: "[{o} {hi}]", feature: FeatureGeminiInlineText},
		{name: "empty fileUri", response: `{}`, parts: `[{"fileData":{"mimeType":"video/mp4"}}]`, err: "parts[0].fileData.fileUri is required"},
		{name: "fileData without mimeType", response: `{"output":"o"}`, parts: `[{"fileData":{"fileUri":"gs://b/o"}}]`, want: "[{o} {[content not forwarded]}]", feature: FeatureToolResultMultimodalContent, strict: "tool_result_multimodal_content"},
		{name: "empty media", response: `{}`, parts: `[{"inlineData":{"mimeType":"image/png"}}]`, err: "parts[0].inlineData.data is required"},
		{name: "empty part", response: `{}`, parts: `[{}]`, err: "parts[0] has no content"},
		{name: "two arms", response: `{}`, parts: `[{"inlineData":{"mimeType":"image/png","data":"aQ=="},"fileData":{"fileUri":"x"}}]`, err: "both inlineData and fileData"},
		{name: "unknown member", response: `{}`, parts: `[{"inlineData":{"mimeType":"image/png","data":"aQ=="},"surprise":1}]`, err: "surprise"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(geminiToolResult(tc.response, tc.parts))
			decoded, _, err := DecodeGeminiRequest(body, fileResultPolicy(), UpstreamChatCompletions)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			result := decoded.Request.Turns[len(decoded.Request.Turns)-1].Parts[0].(CanonicalFunctionResult)
			if got := fmt.Sprint(result.Parts); got != tc.want {
				t.Fatalf("parts = %s, want %s", got, tc.want)
			}
			if tc.feature != "" && !reportHasFeature(decoded.Report, tc.feature) {
				t.Fatalf("no %s in %v", tc.feature, decoded.Report.Losses)
			}
			_, _, err = DecodeGeminiRequest(body, StrictLossPolicy(), UpstreamChatCompletions)
			if tc.strict != "" && (err == nil || !strings.Contains(err.Error(), tc.strict)) {
				t.Fatalf("strict err = %v, want %q", err, tc.strict)
			}
		})
	}
}

func TestGeminiFunctionResponseSchedulingIsALoss(t *testing.T) {
	for _, member := range []string{`"scheduling":"SILENT"`, `"willContinue":false`} {
		body := []byte(strings.Replace(geminiToolResult(`{"output":"o"}`, `[]`), `"parts":[]}`, member+`}`, 1))
		decoded, _, err := DecodeGeminiRequest(body, fileResultPolicy(), UpstreamChatCompletions)
		if err != nil || !reportHasFeature(decoded.Report, FeatureGeminiPartMetadata) {
			t.Fatalf("%s: %v %v", member, err, decoded.Report.Losses)
		}
		if _, _, err := DecodeGeminiRequest(body, StrictLossPolicy(), UpstreamChatCompletions); err == nil {
			t.Fatalf("%s: strict policy accepted the loss", member)
		}
	}
}
