package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

func interactionsWireError(err error) error {
	return upstreamWireError(UpstreamInteractions, http.StatusOK, err)
}

// interactionsTerminal classifies the status of an interaction that ended.
func interactionsTerminal(v geminiinteractions.Interaction) (CanonicalResponseStatus, error) {
	switch v.Status {
	case "completed", "requires_action":
		return CanonicalResponseCompleted, nil
	case "incomplete", "budget_exceeded", "requires_continuation", "too_many_tool_calls":
		// A continuation-shaped terminal: the upstream wants another hop.
		return CanonicalResponseIncomplete, nil
	case "failed", "cancelled":
		return CanonicalResponseFailed, nil
	}
	return "", interactionsWireError(fmt.Errorf("an interaction that ended has status %q", v.Status))
}

func interactionsFailure(v geminiinteractions.Interaction) string {
	for _, e := range v.Errors {
		if e.Message != "" {
			return e.Message
		}
	}
	return "the interaction ended with status " + v.Status
}

// decodeInteractionsResponse decodes an upstream interaction.
func decodeInteractionsResponse(body []byte, context *ExchangeContext) (CanonicalResponse, ConversionReport, error) {
	var report ConversionReport
	v, err := geminiinteractions.DecodeInteraction(body)
	if err != nil {
		return CanonicalResponse{}, report, interactionsWireError(err)
	}
	usage, err := interactionsUsage(v.Usage, &report)
	if err != nil {
		return CanonicalResponse{}, report, err
	}
	out := CanonicalResponse{ID: v.ID, Model: v.Model, Usage: usage}
	if out.Model == "" {
		out.Model = context.UpstreamModel
	}
	if out.Status, err = interactionsTerminal(v); err != nil {
		return CanonicalResponse{}, report, err
	}
	// The continuation handle is opaque upstream state, forwarded only to a
	// client of the family that issued it (the renderers decide).
	var continuation string
	if len(v.ContinuationToken) > 0 {
		if err := json.Unmarshal(v.ContinuationToken, &continuation); err != nil || continuation == "" {
			return CanonicalResponse{}, report, interactionsWireError(errors.New("invalid continuation_token"))
		}
		out.ContinuationToken = continuation
	}
	if v.Status == "requires_continuation" && continuation == "" {
		return CanonicalResponse{}, report, interactionsWireError(errors.New("continuation status without a continuation_token"))
	}
	var message *CanonicalMessageItem
	say := func(part CanonicalPart) {
		if message == nil {
			message = &CanonicalMessageItem{Role: CanonicalAssistant}
			out.Items = append(out.Items, message)
		}
		message.Parts = append(message.Parts, part)
	}
	out.Stop.Reason = CanonicalStopEndTurn
	for i, step := range v.Steps {
		path := fmt.Sprintf("steps[%d]", i)
		// A signature attached to a content part is a provider artifact the
		// client dialect cannot reproduce: record it instead of dropping it.
		for _, signature := range []*string{contentSignature(step.Content), contentSignature(step.Summary)} {
			if signature == nil || *signature == "" {
				continue
			}
			if err := report.Lose(context.lossPolicy(), FeatureGeminiResponseThoughtSignature, path,
				"a signature on a content part cannot be reproduced for this client"); err != nil {
				return CanonicalResponse{}, report, err
			}
		}
		// A signature on a call or result step is carried as its own replay
		// unit anchored by step type and id; a thought step is sealed whole.
		if step.Type != "thought" && step.Signature != "" {
			identity := step.ID
			if identity == "" {
				identity = step.CallID
			}
			artifact, err := json.Marshal(map[string]any{
				"step_type": step.Type, "step_id": identity, "signature": step.Signature,
			})
			if err != nil {
				return CanonicalResponse{}, report, err
			}
			token, ok := context.sealReasoning(reasoningInteractionsStepSignature, artifact)
			if !ok {
				if err := report.Lose(context.lossPolicy(), FeatureGeminiThoughtSignature, path,
					"a step signature cannot be reproduced for this client"); err != nil {
					return CanonicalResponse{}, report, err
				}
			} else {
				item, err := canonicalSealedReasoning(context.IDs, token)
				if err != nil {
					return CanonicalResponse{}, report, err
				}
				message = nil
				out.Items = append(out.Items, item)
			}
		}
		switch step.Type {
		case "user_input":
			// A stored interaction repeats its input; it is not the reply.
		case "model_output":
			if message, failed := step.Failure(); failed {
				return CanonicalResponse{}, report, &UpstreamSemanticFailureError{Message: message}
			}
			text, all := geminiinteractions.Text(step.Content)
			if !all {
				return CanonicalResponse{}, report, &UnrepresentableError{
					Protocol: string(UpstreamInteractions), Path: path, Detail: "only text output can be represented for this client",
				}
			}
			if err := interactionsAnnotations(step.Content, path, context, &report); err != nil {
				return CanonicalResponse{}, report, err
			}
			say(CanonicalText{Text: text})
		case "thought":
			text, _ := geminiinteractions.Text(step.Summary)
			if text != "" {
				shown, err := context.showThought(text, path, &report)
				if err != nil {
					return CanonicalResponse{}, report, err
				}
				if shown != nil {
					say(shown)
				}
			}
			if step.Signature == "" {
				if err := loseInteractionsThought(step, path, context, &report); err != nil {
					return CanonicalResponse{}, report, err
				}
				continue
			}
			raw, err := json.Marshal(step)
			if err != nil {
				return CanonicalResponse{}, report, err
			}
			token, ok := context.sealReasoning(reasoningInteractionStep, raw)
			if !ok {
				if err := loseInteractionsThought(step, path, context, &report); err != nil {
					return CanonicalResponse{}, report, err
				}
				continue
			}
			item, err := canonicalSealedReasoning(context.IDs, token)
			if err != nil {
				return CanonicalResponse{}, report, err
			}
			message = nil
			out.Items = append(out.Items, item)
		case "function_call":
			arguments := ParseToolArguments(string(step.Arguments))
			if !arguments.IsObject {
				return CanonicalResponse{}, report, interactionsWireError(fmt.Errorf("%s.arguments is not an object", path))
			}
			name, namespace := context.ToolNames.clientCallName(step.Name)
			message = nil
			out.Items = append(out.Items, &CanonicalFunctionCallItem{CallID: step.ID, Name: name, Namespace: namespace, Arguments: arguments})
			out.Stop.Reason = CanonicalStopToolUse
		default:
			// A built-in provider step is sealed whole so an Interactions target
			// can re-insert it at its position; a visible string result maps to
			// the client's text under an observability Note.
			if visible := providerStepText(step); visible != "" {
				if message == nil {
					message = &CanonicalMessageItem{Role: CanonicalAssistant}
					out.Items = append(out.Items, message)
				}
				message.Parts = append(message.Parts, CanonicalText{Text: visible})
				if err := report.Note(FeatureGeminiProviderTools, path,
					"the provider step's visible result text is mapped to client text"); err != nil {
					return CanonicalResponse{}, report, err
				}
			}
			message = nil
			raw := step.Raw
			if len(raw) == 0 {
				var err error
				raw, err = json.Marshal(step)
				if err != nil {
					return CanonicalResponse{}, report, err
				}
			}
			if token, ok := context.sealReasoning(reasoningInteractionProviderStep, raw); ok {
				item, err := canonicalSealedReasoning(context.IDs, token)
				if err != nil {
					return CanonicalResponse{}, report, err
				}
				out.Items = append(out.Items, item)
				continue
			}
			if err := report.Lose(context.lossPolicy(), FeatureGeminiProviderTools, path,
				"a step of a provider-executed tool cannot be reproduced for this client"); err != nil {
				return CanonicalResponse{}, report, err
			}
		}
	}
	switch out.Status {
	case CanonicalResponseIncomplete:
		out.Stop.Reason, out.IncompleteReason = CanonicalStopMaxTokens, "max_output_tokens"
		if continuation != "" {
			out.IncompleteReason = "CONTINUATION"
		}
	case CanonicalResponseFailed:
		out.Stop.Reason, out.ErrorMessage = CanonicalStopEndTurn, interactionsFailure(v)
	}
	if err := interactionsMetadata(v, context, &report); err != nil {
		return CanonicalResponse{}, report, err
	}
	if err := ValidateCanonicalResponse(out); err != nil {
		return CanonicalResponse{}, report, interactionsWireError(err)
	}
	return out, report, nil
}

const thoughtMediaLostDetail = "a medium in a thought summary cannot be reproduced for this client"

// loseInteractionsThought decides the parts of a thought that neither the
// visible reply nor a sealed artifact carries. A stream makes this decision
// when the step ends: a signature can follow its summary, or never arrive.
func loseInteractionsThought(step geminiinteractions.Step, path string, context *ExchangeContext, report *ConversionReport) error {
	for _, content := range step.Summary {
		if content.Type != "text" {
			if err := report.Lose(context.lossPolicy(), FeatureProviderReasoningText, path+".summary", thoughtMediaLostDetail); err != nil {
				return err
			}
			break
		}
	}
	if step.Signature != "" {
		return report.Lose(context.lossPolicy(), FeatureGeminiResponseThoughtSignature, path+".signature",
			"a thought signature cannot be reproduced for this client")
	}
	return nil
}

// showThought is the client's form of a provider's readable thought, or nil
// where the operator does not show it.
func (c *ExchangeContext) showThought(text, path string, report *ConversionReport) (CanonicalPart, error) {
	if c.Capabilities.ProviderReasoningThinking {
		return CanonicalThinkingPart{Text: text, Signature: SyntheticThinkingSignature},
			report.Note(FeatureProviderReasoningText, path, providerThinkingShownDetail)
	}
	if c.Capabilities.ProviderReasoningText {
		return CanonicalText{Text: text}, report.Note(FeatureProviderReasoningText, path, chatProviderReasoningMappedDetail)
	}
	return nil, report.Lose(c.lossPolicy(), FeatureProviderReasoningText, path, chatProviderReasoningDroppedDetail)
}

func interactionsAnnotations(contents []geminiinteractions.Content, path string, context *ExchangeContext, report *ConversionReport) error {
	for _, content := range contents {
		if content.Annotations != nil {
			return report.Lose(context.lossPolicy(), FeatureGeminiGroundingMetadata, path+".annotations",
				"text annotations cannot be reproduced for this client")
		}
	}
	return nil
}

// interactionsMetadata decides what the envelope carries beside the reply.
func interactionsMetadata(v geminiinteractions.Interaction, context *ExchangeContext, report *ConversionReport) error {
	if v.ServiceTier != nil && *v.ServiceTier != "" {
		if err := report.Lose(context.lossPolicy(), FeatureResponseServiceTier, "service_tier",
			"the upstream service tier actually served cannot be reproduced in the target"); err != nil {
			return err
		}
	}
	if u := v.Usage; u != nil && (u.InputByModality != nil || u.CachedByModality != nil || u.OutputByModality != nil ||
		u.ToolUseByModality != nil || u.GroundingToolCounts != nil) {
		return report.Lose(context.lossPolicy(), FeatureGeminiUsageBreakdown, "usage",
			"the usage breakdowns cannot be reproduced for this client")
	}
	return nil
}

// interactionsUsage maps the usage, whose thought tokens are beside its output
// tokens and whose tool-use tokens are beside its input tokens.
func interactionsUsage(u *geminiinteractions.Usage, report *ConversionReport) (CanonicalUsage, error) {
	if u == nil {
		return CanonicalUsage{}, nil
	}
	counts := geminiTokenCounts{
		input: u.TotalInputTokens, toolInput: u.TotalToolUseTokens,
		output: u.TotalOutputTokens, reasoning: u.TotalThoughtTokens,
		cached: u.TotalCachedTokens, total: u.TotalTokens,
	}
	usage, clamp := counts.canonical(usagePresence{
		input: u.TotalInputTokens != nil, output: u.TotalOutputTokens != nil,
		cacheRead: u.TotalCachedTokens != nil, reasoning: u.TotalThoughtTokens != nil, total: u.TotalTokens != nil,
	})
	return usage, clamp.record(report, "usage")
}

// RenderInteractionsResponse renders a reply as an interaction. Its parts are
// the Gemini ones, which the Interactions steps group.
func RenderInteractionsResponse(response CanonicalResponse, context *ExchangeContext) ([]byte, ConversionReport, error) {
	var report ConversionReport
	if err := ValidateCanonicalResponse(response); err != nil {
		return nil, report, err
	}
	if response.Status == CanonicalResponseFailed {
		return nil, report, &UpstreamSemanticFailureError{Message: response.ErrorMessage}
	}
	if context == nil || context.IDs == nil {
		return nil, report, errors.New("render interactions response requires an exchange context")
	}
	parts, finish, err := geminiResponseParts(response, context, &report)
	if err != nil {
		return nil, report, err
	}
	usage, err := geminiResponseUsage(response, context, &report)
	if err != nil {
		return nil, report, err
	}
	out := newInteraction(context.IDs.New("interaction_"), requestedClientModelAlias(response, context))
	for _, part := range parts {
		out.Steps = appendInteractionsPart(out.Steps, part)
	}
	out.Status = interactionsStatus(finish, out.Steps)
	if response.ContinuationToken != "" {
		out.Status = "requires_continuation"
	}
	out.Usage = renderInteractionsUsage(usage)
	if response.ContinuationToken != "" {
		out.ContinuationToken = geminiinteractions.Raw(strconv.Quote(response.ContinuationToken))
	}
	body, err := json.Marshal(out)
	return body, report, err
}

func newInteraction(id, model string) geminiinteractions.Interaction {
	now := interactionsTime()
	return geminiinteractions.Interaction{ID: id, Object: "interaction", Model: model, Status: "in_progress", Created: now, Updated: now}
}

// appendInteractionsPart adds a part to the last step, or opens its own.
func appendInteractionsPart(steps []geminiinteractions.Step, part geminiPart) []geminiinteractions.Step {
	if call := part.FunctionCall; call != nil {
		return append(steps, geminiinteractions.Step{Type: "function_call", ID: call.ID, Name: call.Name, Arguments: call.Args})
	}
	kind := "model_output"
	if part.Thought != nil && *part.Thought {
		kind = "thought"
	}
	// A signature ends the thought it signs.
	if n := len(steps); n == 0 || steps[n-1].Type != kind || steps[n-1].Signature != "" {
		steps = append(steps, geminiinteractions.Step{Type: kind})
	}
	step := &steps[len(steps)-1]
	if text := derefString(part.Text); text != "" {
		contents := &step.Content
		if kind == "thought" {
			contents = &step.Summary
		}
		*contents = append(*contents, geminiinteractions.Content{Type: "text", Text: &text})
	}
	if part.ThoughtSignature != nil {
		step.Signature = *part.ThoughtSignature
	}
	return steps
}

// interactionsStatus is the status of a finished reply. The API has no status
// for a refusal; the note of the finish reason names it.
func interactionsStatus(finish string, steps []geminiinteractions.Step) string {
	if geminiContinuationReason(finish) {
		return "requires_continuation"
	}
	if finish != "STOP" {
		return "incomplete"
	}
	for _, step := range steps {
		if step.Type == "function_call" {
			return "requires_action"
		}
	}
	return "completed"
}

func renderInteractionsUsage(u *geminiUsage) *geminiinteractions.Usage {
	if u == nil {
		return nil
	}
	return &geminiinteractions.Usage{
		TotalInputTokens: u.PromptTokenCount, TotalCachedTokens: u.CachedContentTokenCount, TotalOutputTokens: u.CandidatesTokenCount,
		TotalThoughtTokens: u.ThoughtsTokenCount, TotalTokens: u.TotalTokenCount,
	}
}

// contentSignature returns the first per-content signature, if any.
func contentSignature(contents []geminiinteractions.Content) *string {
	for _, content := range contents {
		if content.Signature != nil {
			return content.Signature
		}
	}
	return nil
}

// providerStepText returns a provider step's visible result text: a string
// result, or nothing when the provider's shape is opaque.
func providerStepText(step geminiinteractions.Step) string {
	var text string
	if len(step.Result) > 0 && json.Unmarshal(step.Result, &text) == nil {
		return text
	}
	return ""
}
