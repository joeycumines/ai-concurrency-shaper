package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestBuildTranscodeMappingsDefaultToolResultImages(t *testing.T) {
	mappings, err := buildTranscodeMappings(nil, true, true, false, transcodeCLIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 2 {
		t.Fatalf("mappings = %d, want 2", len(mappings))
	}
	for i, m := range mappings {
		cap := m.Mapping.ChatCapabilities
		if !cap.ToolResultImages || !cap.ImageInput {
			t.Fatalf("mapping %d capabilities = %+v, want tool_result_images and image_input enabled by default", i, cap)
		}
	}

	// Explicit negation withdraws tool_result_images while keeping image_input.
	withdrawn, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{
		negatedCapabilities: map[string]struct{}{"tool_result_images": {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if withdrawn[0].Mapping.ChatCapabilities.ToolResultImages {
		t.Fatalf("capabilities = %+v, want tool_result_images withdrawn", withdrawn[0].Mapping.ChatCapabilities)
	}
	if !withdrawn[0].Mapping.ChatCapabilities.ImageInput {
		t.Fatalf("capabilities = %+v, want image_input preserved", withdrawn[0].Mapping.ChatCapabilities)
	}

	// Strict defaults keep tool_result_images off unless explicitly enabled.
	strict, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{
		strictDefaults: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strict[0].Mapping.ChatCapabilities.ToolResultImages {
		t.Fatalf("strict capabilities = %+v, want tool_result_images unset", strict[0].Mapping.ChatCapabilities)
	}

	strictOptIn, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{
		strictDefaults: true,
		capabilities:   transcode.ChatCapabilities{ToolResultImages: true, ImageInput: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strictOptIn[0].Mapping.ChatCapabilities.ToolResultImages {
		t.Fatalf("strict opt-in capabilities = %+v, want tool_result_images enabled", strictOptIn[0].Mapping.ChatCapabilities)
	}
}

func TestDefaultResponsesToChatRendersToolResultImagesMultipart(t *testing.T) {
	const reqBody = `{
		"model": "kimi-k3-1-pro",
		"stream": false,
		"input": [
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "Inspect the render."}]},
			{"type": "function_call", "call_id": "call_img_1", "name": "view_image", "arguments": "{\"path\":\"front.png\"}"},
			{"type": "function_call_output", "call_id": "call_img_1", "output": [
				{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo=", "detail": "high"}
			]}
		]
	}`

	// Default Responses->Chat mapping renders the image as a multipart image_url
	// block inside role:tool with no multimodal or envelope loss.
	defaultMappings, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mapping := defaultMappings[0].Mapping
	decoded, echo, err := transcode.DecodeResponsesRequest([]byte(reqBody), mapping.LossPolicy)
	if err != nil {
		t.Fatalf("decode responses request: %v", err)
	}
	if len(decoded.Report.Losses) != 0 {
		t.Fatalf("unexpected decode losses: %+v", decoded.Report.Losses)
	}
	ctx := &transcode.ExchangeContext{
		LossPolicy:               mapping.LossPolicy,
		OriginalResponsesRequest: echo,
	}
	rendered, renderReport, err := transcode.RenderChatRequest(decoded.Request, ctx, mapping.ChatCapabilities)
	if err != nil {
		t.Fatalf("render chat request: %v", err)
	}
	for _, loss := range renderReport.Losses {
		if loss.Feature == transcode.FeatureToolResultMultimodalContent || loss.Feature == transcode.FeatureToolResultJSONEnvelope {
			t.Fatalf("default render fell back to text envelope: %+v", renderReport.Losses)
		}
	}
	var chatReq struct {
		Messages []struct {
			Role       string          `json:"role"`
			ToolCallID string          `json:"tool_call_id"`
			Content    json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rendered, &chatReq); err != nil {
		t.Fatalf("unmarshal chat request: %v", err)
	}
	var toolContent json.RawMessage
	for _, msg := range chatReq.Messages {
		if msg.Role == "tool" && msg.ToolCallID == "call_img_1" {
			toolContent = msg.Content
			break
		}
	}
	if len(toolContent) == 0 {
		t.Fatalf("rendered chat request missing tool message: %s", rendered)
	}
	var blocks []struct {
		Type     string `json:"type"`
		ImageURL *struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(toolContent, &blocks); err != nil {
		t.Fatalf("tool content is not a multipart block array (%v): %s", err, toolContent)
	}
	if len(blocks) != 1 || blocks[0].Type != "image_url" || blocks[0].ImageURL == nil {
		t.Fatalf("tool blocks = %+v, want 1 image_url block", blocks)
	}
	if blocks[0].ImageURL.URL != "data:image/png;base64,iVBORw0KGgo=" || blocks[0].ImageURL.Detail != "high" {
		t.Fatalf("image_url = %+v, want data URL with high detail", blocks[0].ImageURL)
	}

	// Withdrawing !tool_result_images restores the tool_result_json_envelope fallback.
	withdrawnMappings, err := buildTranscodeMappings(nil, true, false, false, transcodeCLIOptions{
		negatedCapabilities: map[string]struct{}{"tool_result_images": {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wMapping := withdrawnMappings[0].Mapping
	wCtx := &transcode.ExchangeContext{
		LossPolicy:               wMapping.LossPolicy,
		OriginalResponsesRequest: echo,
	}
	wRendered, wReport, err := transcode.RenderChatRequest(decoded.Request, wCtx, wMapping.ChatCapabilities)
	if err != nil {
		t.Fatalf("render with !tool_result_images: %v", err)
	}
	if !strings.Contains(string(wRendered), `\"transcode_version\":1`) {
		t.Fatalf("expected tool_result_json_envelope fallback when withdrawn: %s", wRendered)
	}
	var sawMultimodal, sawEnvelope bool
	for _, loss := range wReport.Losses {
		if loss.Feature == transcode.FeatureToolResultMultimodalContent {
			sawMultimodal = true
		}
		if loss.Feature == transcode.FeatureToolResultJSONEnvelope {
			sawEnvelope = true
		}
	}
	if !sawMultimodal || !sawEnvelope {
		t.Fatalf("expected multimodal + envelope losses when withdrawn, got %+v", wReport.Losses)
	}
}
