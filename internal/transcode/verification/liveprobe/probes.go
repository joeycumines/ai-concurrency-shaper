package main

import (
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

type probeSpec struct {
	name       string
	endpoint   endpointClass
	direction  string
	model      string
	buildBody  func(model string) ([]byte, []string, error)
	decodeResp func(body []byte) error
}

func allowAllPolicy() transcode.LossPolicy {
	p := transcode.LossPolicy{Allowed: map[transcode.Feature]struct{}{}}
	for _, k := range transcode.RegisteredLossKeys() {
		p.Allowed[k] = struct{}{}
	}
	return p
}

func defaultContext(model string) *transcode.ExchangeContext {
	return &transcode.ExchangeContext{
		UpstreamModel: model,
		LossPolicy:    allowAllPolicy(),
	}
}

func reportKeys(r transcode.ConversionReport) []string {
	if len(r.Losses) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.Losses))
	for _, l := range r.Losses {
		out = append(out, string(l.Feature)+":"+l.Path)
	}
	return out
}

func builtInProbes() []probeSpec {
	return []probeSpec{
		{
			name:      "openrouter-messages-to-chat-basic",
			endpoint:  endpointOpenRouterChat,
			direction: "messages->chat",
			model:     defaultOpenRouterModel,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"model":"claude-sonnet-4-5","max_tokens":32,"messages":[{"role":"user","content":"Reply with the single word pong."}]}`)
				dec, err := transcode.DecodeMessagesRequest(src, allowAllPolicy())
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderChatRequest(dec.Request, defaultContext(model), transcode.ChatCapabilities{ParallelToolCalls: true})
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, _, err := transcode.DecodeChatResponseWithPolicy(body, transcode.ChatCapabilities{}, allowAllPolicy(), nil)
				return err
			},
		},
		{
			name:      "openrouter-messages-to-responses-multiturn",
			endpoint:  endpointOpenRouterResponses,
			direction: "messages->responses",
			model:     defaultOpenRouterModel,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"model":"claude-sonnet-4-5","max_tokens":32,"messages":[{"role":"user","content":"Say hi."},{"role":"assistant","content":"hi"},{"role":"user","content":"Reply with pong."}]}`)
				dec, err := transcode.DecodeMessagesRequest(src, allowAllPolicy())
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderResponsesRequest(dec.Request, defaultContext(model))
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, err := transcode.DecodeResponsesResponse(body)
				return err
			},
		},
		{
			name:      "openrouter-gemini-to-messages-basic",
			endpoint:  endpointOpenRouterMessages,
			direction: "gemini->messages",
			model:     defaultOpenRouterModel,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"contents":[{"role":"user","parts":[{"text":"Reply with pong."}]}],"generationConfig":{"maxOutputTokens":32}}`)
				dec, _, err := transcode.DecodeGeminiRequest(src, allowAllPolicy(), transcode.UpstreamMessages)
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderMessagesRequest(dec.Request, defaultContext(model))
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, _, err := transcode.DecodeMessagesResponse(body, allowAllPolicy())
				return err
			},
		},
		{
			name:      "gemini-messages-to-gemini-basic",
			endpoint:  endpointGemini,
			direction: "messages->gemini",
			model:     defaultGeminiModel,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"model":"claude-sonnet-4-5","max_tokens":32,"messages":[{"role":"user","content":"Reply with pong."}]}`)
				dec, err := transcode.DecodeMessagesRequest(src, allowAllPolicy())
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderGeminiRequest(dec.Request, defaultContext(model))
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, _, err := transcode.DecodeGeminiResponse(body, transcode.ChatCapabilities{}, allowAllPolicy(), nil, nil)
				return err
			},
		},
		{
			name:      "copilot-responses-assistant-output-text",
			endpoint:  endpointCopilotResponses,
			direction: "messages->responses",
			model:     defaultCopilotOpenAI,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"model":"claude-sonnet-4-5","max_tokens":32,"messages":[{"role":"user","content":"Say hi."},{"role":"assistant","content":"hi"},{"role":"user","content":"Reply with pong."}]}`)
				dec, err := transcode.DecodeMessagesRequest(src, allowAllPolicy())
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderResponsesRequest(dec.Request, defaultContext(model))
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, err := transcode.DecodeResponsesResponse(body)
				return err
			},
		},
		{
			name:      "copilot-responses-assistant-input-text-refusal-shape",
			endpoint:  endpointCopilotResponses,
			direction: "wire-probe",
			model:     defaultCopilotOpenAI,
			buildBody: func(model string) ([]byte, []string, error) {
				body := fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"role":"assistant","content":[{"type":"input_text","text":"hello"}]},{"role":"user","content":[{"type":"input_text","text":"pong"}]}],"max_output_tokens":16}`, model)
				return []byte(body), nil, nil
			},
		},
		{
			name:      "copilot-messages-basic",
			endpoint:  endpointCopilotMessages,
			direction: "gemini->messages",
			model:     defaultCopilotClaude,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"contents":[{"role":"user","parts":[{"text":"Reply with pong."}]}],"generationConfig":{"maxOutputTokens":32}}`)
				dec, _, err := transcode.DecodeGeminiRequest(src, allowAllPolicy(), transcode.UpstreamMessages)
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderMessagesRequest(dec.Request, defaultContext(model))
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, _, err := transcode.DecodeMessagesResponse(body, allowAllPolicy())
				return err
			},
		},
		{
			name:      "nvidia-chat-responses-to-chat-basic",
			endpoint:  endpointNVIDIAChat,
			direction: "responses->chat",
			model:     defaultNVIDIAModel,
			buildBody: func(model string) ([]byte, []string, error) {
				src := []byte(`{"model":"gpt-5","input":[{"role":"user","content":[{"type":"input_text","text":"Reply with pong."}]}],"max_output_tokens":32}`)
				dec, _, err := transcode.DecodeResponsesRequest(src, allowAllPolicy())
				if err != nil {
					return nil, nil, err
				}
				body, rep, err := transcode.RenderChatRequest(dec.Request, defaultContext(model), transcode.ChatCapabilities{ParallelToolCalls: true})
				return body, append(reportKeys(dec.Report), reportKeys(rep)...), err
			},
			decodeResp: func(body []byte) error {
				_, _, err := transcode.DecodeChatResponseWithPolicy(body, transcode.ChatCapabilities{}, allowAllPolicy(), nil)
				return err
			},
		},
	}
}
