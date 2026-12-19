package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

// RenderInteractionsRequest renders a canonical request as a stateless Gemini
// Interactions create request: the whole conversation is in input, and nothing
// is stored.
func RenderInteractionsRequest(request CanonicalRequest, context *ExchangeContext) ([]byte, ConversionReport, error) {
	var report ConversionReport
	policy := context.lossPolicy()
	if err := ValidateCanonicalRequest(request); err != nil {
		return nil, report, err
	}
	if err := RequirePortableArtifacts(request, policy, &report); err != nil {
		return nil, report, err
	}
	if err := responsesEchoLosses(context, &report, echoCarriage{}); err != nil {
		return nil, report, err
	}
	system, err := geminiSystemParts(request, policy, &report)
	if err != nil {
		return nil, report, err
	}
	var instruction []string
	for _, part := range system {
		instruction = append(instruction, *part.Text)
	}
	steps, err := interactionsSteps(request, context, &report)
	if err != nil {
		return nil, report, err
	}
	if len(steps) == 0 {
		return nil, report, errors.New("request has no input")
	}
	input, err := json.Marshal(steps)
	if err != nil {
		return nil, report, err
	}
	out := geminiinteractions.Request{
		Model:  request.ClientModel,
		Input:  input,
		Store:  new(false),
		Stream: new(request.Stream),
	}
	if request.ContinuationToken != "" {
		// Opaque upstream state, forwarded unchanged as the wire's raw member.
		out.ContinuationToken = geminiinteractions.Raw(strconv.Quote(request.ContinuationToken))
	}
	if context != nil && context.UpstreamModel != "" {
		out.Model = context.UpstreamModel
	}
	if len(instruction) > 0 {
		out.SystemInstruction = new(strings.Join(instruction, "\n"))
	}
	for i, tool := range request.Tools {
		if tool.Strict != nil && *tool.Strict {
			if err := report.Lose(policy, FeatureGeminiToolStrictness, fmt.Sprintf("tools[%d].strict", i),
				"per-tool strictness cannot be reproduced in an Interactions request"); err != nil {
				return nil, report, err
			}
		}
		out.Tools = append(out.Tools, geminiinteractions.Tool{
			Type: "function", Name: tool.Name, Description: tool.Description, Parameters: tool.JSONSchema,
		})
	}
	cfg := geminiinteractions.GenerationConfig{
		Temperature: request.Temperature, TopP: request.TopP,
		MaxOutputTokens: request.MaxOutputTokens, StopSequences: request.StopSequences,
	}
	if choice := request.ToolChoice; choice != nil {
		var value any
		switch choice.Mode {
		case "auto", "none":
			value = choice.Mode
		case "required":
			value = "any"
		case "named":
			value = geminiinteractions.ToolChoiceConfig{AllowedTools: &geminiinteractions.AllowedTools{Mode: "any", Tools: []string{choice.Name}}}
		default:
			return nil, report, fmt.Errorf("unsupported tool choice mode %q", choice.Mode)
		}
		if cfg.ToolChoice, err = json.Marshal(value); err != nil {
			return nil, report, err
		}
	}
	if context != nil && (context.Capabilities.ProviderReasoningThinking || context.GeminiIncludeThoughts) {
		cfg.ThinkingSummaries = new("auto")
	}
	if cfg.Temperature != nil || cfg.TopP != nil || cfg.MaxOutputTokens != nil || len(cfg.StopSequences) > 0 ||
		cfg.ToolChoice != nil || cfg.ThinkingSummaries != nil {
		out.GenerationConfig = &cfg
	}
	if schema := request.StructuredOutput; schema != nil {
		format := geminiinteractions.TextFormat{Type: "text", MimeType: "application/json", Schema: schema.Schema}
		if out.ResponseFormat, err = json.Marshal(format); err != nil {
			return nil, report, err
		}
		if !schema.Strict {
			if err := report.Note(FeatureStructuredOutput, "structured_output.strict",
				"the client asked for best-effort structured output, but this upstream constrains output to the schema in every case"); err != nil {
				return nil, report, err
			}
		}
	}
	if request.TopK != nil {
		if err := report.Lose(policy, FeatureTopK, "top_k", "top-k sampling is not part of an Interactions request"); err != nil {
			return nil, report, err
		}
	}
	if _, err := chargeParallelTools(request, false, "parallel_tool_calls", &report, policy); err != nil {
		return nil, report, err
	}
	if err := geminiControlLosses(request, policy, &report); err != nil {
		return nil, report, err
	}
	body, err := json.Marshal(out)
	return body, report, err
}

// interactionsSteps renders the dialog, one step per kind of content, in order.
func interactionsSteps(request CanonicalRequest, context *ExchangeContext, report *ConversionReport) ([]geminiinteractions.Step, error) {
	policy := context.lossPolicy()
	replay := newNamespaceReplayResolve(context.toolNames(), request.Tools, policy, report)
	names := map[string]string{}
	var steps []geminiinteractions.Step
	for i, turn := range request.Turns {
		if err := loseTurnPhase(policy, report, turn, fmt.Sprintf("turns[%d]", i)); err != nil {
			return nil, err
		}
		kind := "user_input"
		switch turn.Role {
		case CanonicalSystem, CanonicalDeveloper:
			continue
		case CanonicalAssistant:
			kind = "model_output"
		}
		var contents []geminiinteractions.Content
		flush := func() {
			if len(contents) > 0 {
				steps = append(steps, geminiinteractions.Step{Type: kind, Content: contents})
				contents = nil
			}
		}
		before := len(steps)
		for j, part := range turn.Parts {
			path := fmt.Sprintf("turns[%d].parts[%d]", i, j)
			switch p := part.(type) {
			case CanonicalThinkingPart:
				continue // the proxy's own; a real one was refused by validation
			case CanonicalReasoning:
				flush()
				if p.Kind == reasoningInteractionsStepSignature {
					var record struct {
						StepType  string `json:"step_type"`
						StepID    string `json:"step_id"`
						Signature string `json:"signature"`
					}
					if err := json.Unmarshal(p.Data, &record); err != nil {
						return nil, fmt.Errorf("%s: %w", path, errInvalidReasoning)
					}
					for i := range steps {
						if steps[i].Type != record.StepType {
							continue
						}
						if steps[i].ID == record.StepID || (steps[i].CallID != "" && steps[i].CallID == record.StepID) {
							steps[i].Signature = record.Signature
							break
						}
					}
					continue
				}
				if _, ok := restoredMessagePhase(p.Data); ok {
					// A sealed message phase is Responses metadata, never a
					// thought step.
					if err := loseRestoredMessagePhase(policy, report, path); err != nil {
						return nil, err
					}
					continue
				}
				var step geminiinteractions.Step
				if err := json.Unmarshal(p.Data, &step); err != nil {
					return nil, fmt.Errorf("%s: %w", path, errInvalidReasoning)
				}
				steps = append(steps, step)
			case CanonicalFunctionCall:
				flush()
				name, err := replay.wireName(p, path)
				if err != nil {
					return nil, err
				}
				names[p.CallID] = name
				steps = append(steps, geminiinteractions.Step{Type: "function_call", ID: p.CallID, Name: name, Arguments: p.Arguments})
			case CanonicalFunctionResult:
				flush()
				name, ok := names[p.CallID]
				if !ok {
					return nil, fmt.Errorf("%s: function result references call %q with no earlier call in the request", path, p.CallID)
				}
				result, err := interactionsResult(p, path, report)
				if err != nil {
					return nil, err
				}
				steps = append(steps, geminiinteractions.Step{
					Type: "function_result", CallID: p.CallID, Name: name, IsError: p.IsError, Result: result,
				})
			default:
				content, err := interactionsContent(part, path, report)
				if err != nil {
					return nil, err
				}
				contents = append(contents, content)
			}
		}
		flush()
		if len(steps) == before {
			return nil, fmt.Errorf("turn %d has no content that this upstream can carry", i)
		}
	}
	return steps, nil
}

// interactionsResult renders a tool result: text as a string, anything else as
// contents.
func interactionsResult(result CanonicalFunctionResult, path string, report *ConversionReport) (json.RawMessage, error) {
	if len(result.Parts) == 0 {
		return json.RawMessage(`""`), nil
	}
	if text, ok := result.Parts[0].(CanonicalText); ok && len(result.Parts) == 1 {
		return json.Marshal(text.Text)
	}
	var contents []geminiinteractions.Content
	for k, part := range result.Parts {
		content, err := interactionsContent(part, fmt.Sprintf("%s.parts[%d]", path, k), report)
		if err != nil {
			return nil, err
		}
		contents = append(contents, content)
	}
	return json.Marshal(contents)
}

func interactionsContent(part CanonicalPart, path string, report *ConversionReport) (geminiinteractions.Content, error) {
	switch p := part.(type) {
	case CanonicalText:
		return geminiinteractions.Content{Type: "text", Text: &p.Text}, nil
	case CanonicalRefusal:
		return geminiinteractions.Content{Type: "text", Text: &p.Text},
			report.Note(FeatureGeminiRefusalText, path, "refusal content is rendered as ordinary text")
	case CanonicalImage:
		return geminiinteractions.Content{Type: "image", MimeType: p.MediaType, Data: p.Base64, URI: p.URL}, nil
	case CanonicalDocument:
		if p.URL != "" || (p.Base64 != "" && p.MediaType != "") {
			return geminiinteractions.Content{Type: "document", MimeType: p.MediaType, Data: p.Base64, URI: p.URL}, nil
		}
	}
	return geminiinteractions.Content{}, &UnrepresentableError{
		Protocol: "interactions", Path: path, Detail: fmt.Sprintf("the part %T has no Interactions form", part),
	}
}
