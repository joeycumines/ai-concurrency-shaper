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

package transcode

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminigeneratecontent"
)

// skipThoughtSignatureValidator is the documented placeholder thought
// signature Google accepts for history the model did not produce.
const skipThoughtSignatureValidator = "skip_thought_signature_validator"

// ResolveGeminiSignaturePlaceholder parses -transcode-gemini-signature-placeholder:
// a documented literal, raw:<literal>, or base64:<value>. Empty selects the
// documented default.
func ResolveGeminiSignaturePlaceholder(raw string) (string, error) {
	switch {
	case raw == "" || raw == skipThoughtSignatureValidator:
		return skipThoughtSignatureValidator, nil
	case raw == "context_engineering_is_the_way_to_go":
		return raw, nil
	case len(raw) > len("raw:") && raw[:4] == "raw:":
		return raw[4:], nil
	case len(raw) > len("base64:") && raw[:7] == "base64:":
		decoded, err := base64.StdEncoding.DecodeString(raw[7:])
		if err != nil {
			return "", fmt.Errorf("gemini signature placeholder: invalid base64: %w", err)
		}
		return string(decoded), nil
	default:
		return "", fmt.Errorf("gemini signature placeholder %q: want skip_thought_signature_validator, context_engineering_is_the_way_to_go, raw:<literal>, or base64:<value>", raw)
	}
}

// gcallPrefix marks proxy-minted function-call ids; they are never rendered
// as Gemini ids (the upstream must see only its own or client-issued ids).
const gcallPrefix = "gcall_"

// geminiRenderPart is one rendered Gemini content part. The payload members
// are mutually exclusive; thoughtSignature may accompany a functionCall.
type geminiRenderPart struct {
	Text             *string                       `json:"text,omitempty"`
	Thought          *bool                         `json:"thought,omitempty"`
	ThoughtSignature *string                       `json:"thoughtSignature,omitempty"`
	InlineData       *geminigeneratecontent.Blob   `json:"inlineData,omitempty"`
	FunctionCall     *geminiRenderFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiRenderFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiRenderFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiRenderFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
}

// geminiRenderContent is one rendered Gemini content (one canonical turn).
type geminiRenderContent struct {
	Role  string             `json:"role,omitempty"`
	Parts []geminiRenderPart `json:"parts,omitempty"`
}

// geminiRenderTool is one entry of the tools array.
type geminiRenderTool struct {
	FunctionDeclarations []geminiRenderFunctionDeclaration `json:"functionDeclarations,omitempty"`
}

type geminiRenderFunctionDeclaration struct {
	Name                 string          `json:"name,omitempty"`
	Description          string          `json:"description,omitempty"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

// geminiRenderToolConfig is the rendered toolConfig.
type geminiRenderToolConfig struct {
	FunctionCallingConfig geminiRenderFunctionCallingConfig `json:"functionCallingConfig"`
}

type geminiRenderFunctionCallingConfig struct {
	Mode                 string   `json:"mode"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

// geminiRenderGenerationConfig is the rendered generationConfig. Only the
// fields the canonical request can carry are modeled; everything else is a
// loss decided by the caller.
type geminiRenderGenerationConfig struct {
	MaxOutputTokens    *int64          `json:"maxOutputTokens,omitempty"`
	Temperature        *float64        `json:"temperature,omitempty"`
	TopP               *float64        `json:"topP,omitempty"`
	TopK               *int64          `json:"topK,omitempty"`
	StopSequences      []string        `json:"stopSequences,omitempty"`
	ResponseMimeType   *string         `json:"responseMimeType,omitempty"`
	ResponseJSONSchema json.RawMessage `json:"responseJsonSchema,omitempty"`
}

// geminiRenderRequest is the rendered GenerateContent request body.
type geminiRenderRequest struct {
	// ContinuationToken is opaque upstream state, forwarded unchanged.
	ContinuationToken *string                       `json:"continuationToken,omitempty"`
	SystemInstruction *geminiRenderContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiRenderContent         `json:"contents"`
	Tools             []geminiRenderTool            `json:"tools,omitempty"`
	ToolConfig        *geminiRenderToolConfig       `json:"toolConfig,omitempty"`
	GenerationConfig  *geminiRenderGenerationConfig `json:"generationConfig,omitempty"`
}

// RenderGeminiRequest renders a canonical request as a Gemini GenerateContent
// request body (R2G, M2G). Every canonical turn becomes exactly one content,
// in order, never merged. Function-call thought signatures are restored from
// the exchange's signature store; the first function call of each current-turn
// model content without a stored signature gets the documented placeholder
// under the gemini_thought_signature_placeholder loss.
func RenderGeminiRequest(
	request CanonicalRequest,
	context *ExchangeContext,
) ([]byte, ConversionReport, error) {
	var report ConversionReport
	if err := ValidateCanonicalRequest(request); err != nil {
		return nil, report, err
	}
	policy := context.lossPolicy()
	if err := RequirePortableArtifacts(request, policy, &report); err != nil {
		return nil, report, err
	}
	// Responses request fields Gemini cannot reproduce take the shared
	// envelope decision, so a Responses-to-Gemini route never drops a client
	// field silently. Gemini has no reasoning-effort control, no user field,
	// and no store.
	if err := responsesEchoLosses(context, &report, echoCarriage{}); err != nil {
		return nil, report, err
	}

	out := geminiRenderRequest{}
	if request.ContinuationToken != "" {
		token := request.ContinuationToken
		out.ContinuationToken = &token
	}

	systemParts, err := geminiSystemParts(request, policy, &report)
	if err != nil {
		return nil, report, err
	}
	if len(systemParts) > 0 {
		out.SystemInstruction = &geminiRenderContent{Parts: systemParts}
	}

	// One content per canonical turn, in order. The client decoders already
	// group parallel calls and their results into single turns.
	callNames := make(map[string]string) // call id -> function name, for result name resolution
	replay := newNamespaceReplayResolve(context.toolNames(), request.Tools, policy, &report)
	currentTurn := len(request.Turns) // index of the first current-turn model content
	for i, turn := range request.Turns {
		if turn.Role == CanonicalUser {
			hasNonResult := false
			for _, part := range turn.Parts {
				if _, isResult := part.(CanonicalFunctionResult); !isResult {
					hasNonResult = true
					break
				}
			}
			if hasNonResult {
				currentTurn = i + 1
			}
		}
	}

	for i, turn := range request.Turns {
		if turn.Role == CanonicalSystem || turn.Role == CanonicalDeveloper {
			continue
		}
		if err := loseTurnPhase(policy, &report, turn, fmt.Sprintf("turns[%d]", i)); err != nil {
			return nil, report, err
		}
		var role string
		switch turn.Role {
		case CanonicalUser:
			role = "user"
		case CanonicalAssistant:
			role = "model"
		default:
			return nil, report, fmt.Errorf("turn %d has unsupported role %q", i, turn.Role)
		}
		content := geminiRenderContent{Role: role}
		isCurrentModel := role == "model" && i >= currentTurn
		firstCall := true
		for j, part := range turn.Parts {
			path := fmt.Sprintf("turns[%d].parts[%d]", i, j)
			switch p := part.(type) {
			case CanonicalText:
				content.Parts = append(content.Parts, geminiRenderPart{Text: new(p.Text)})
			case CanonicalRefusal:
				if err := report.Note(
					FeatureGeminiRefusalText,
					path,
					"refusal content is rendered as ordinary text; Gemini has no refusal part in a model turn",
				); err != nil {
					return nil, report, err
				}
				content.Parts = append(content.Parts, geminiRenderPart{Text: new(p.Text)})
			case CanonicalThinkingPart:
				// Marker-signature thinking was proxy-synthesized: drop it
				// silently (the scrub contract). A real signature was already
				// refused by ValidateCanonicalRequest, which is the only gate
				// that inspects turn parts (the artifact gate covers
				// request.Artifacts).
				continue
			case CanonicalReasoning:
				if _, ok := restoredMessagePhase(p.Data); ok {
					// A sealed message phase is Responses metadata, never a
					// signed Gemini part.
					if err := loseRestoredMessagePhase(policy, &report, path); err != nil {
						return nil, report, err
					}
					continue
				}
				var signed geminiSignature
				if err := json.Unmarshal(p.Data, &signed); err != nil {
					return nil, report, fmt.Errorf("%s: %w", path, errInvalidReasoning)
				}
				if signed.InlineData != "" {
					// A signed inline part is anchored by its payload hash: the
					// signature attaches to the replayed part that still matches,
					// and a mutated part is a named loss instead.
					want := inlineDataSHA256(signed.InlineData)
					matched := false
					for k := range content.Parts {
						if content.Parts[k].InlineData == nil {
							continue
						}
						if inlineDataSHA256(content.Parts[k].InlineData.Data) == want {
							content.Parts[k].ThoughtSignature = &signed.Signature
							matched = true
							break
						}
					}
					if !matched {
						if err := report.Lose(policy, FeatureAuthenticatedThinking, path,
							"the signed inline part no longer matches the replayed content [cause: anchor_mismatch]"); err != nil {
							return nil, report, err
						}
					}
					continue
				}
				if signed.TextInContent {
					parts, matched := consumeGeminiTextSuffix(content.Parts, derefString(signed.Text))
					if !matched {
						if err := report.Lose(policy, FeatureAuthenticatedThinking, path,
							"the signed part's text no longer matches the replayed content [cause: anchor_mismatch]"); err != nil {
							return nil, report, err
						}
						continue
					}
					content.Parts = parts
				}
				rendered := geminiRenderPart{Text: signed.Text, ThoughtSignature: &signed.Signature}
				if signed.Thought {
					rendered.Thought = new(true)
				}
				if signed.InlineData != "" {
					// A signed inline part restores as inline data, not text.
					rendered.Text = nil
					rendered.InlineData = &geminigeneratecontent.Blob{
						MimeType: signed.InlineMimeType,
						Data:     signed.InlineData,
					}
				}
				content.Parts = append(content.Parts, rendered)
			case CanonicalImage:
				if p.URL != "" {
					if err := report.Lose(
						policy,
						FeatureImageInput,
						path,
						"Gemini fileData accepts only Google file URIs; an image URL cannot be forwarded",
					); err != nil {
						return nil, report, err
					}
					continue
				}
				if p.Detail != "" && p.Detail != "auto" {
					if err := report.Lose(
						policy,
						FeatureGeminiImageDetail,
						path,
						fmt.Sprintf("Gemini has no per-image detail control equivalent to %q", p.Detail),
					); err != nil {
						return nil, report, err
					}
				}
				content.Parts = append(content.Parts, geminiRenderPart{
					InlineData: &geminigeneratecontent.Blob{MimeType: p.MediaType, Data: p.Base64},
				})
			case CanonicalDocument:
				if p.Base64 == "" || p.MediaType != "application/pdf" {
					if err := report.Lose(
						policy,
						FeatureDocumentInput,
						path,
						"only a base64 PDF document can be carried as Gemini inlineData",
					); err != nil {
						return nil, report, err
					}
					continue
				}
				content.Parts = append(content.Parts, geminiRenderPart{
					InlineData: &geminigeneratecontent.Blob{MimeType: p.MediaType, Data: p.Base64},
				})
			case CanonicalFunctionCall:
				// The call's namespace qualifier is resolved for THIS
				// exchange: the Gemini wire carries only the flat name, and
				// the functionResponse name rendered below must match what the
				// model was taught (callNames).
				name, err := replay.wireName(p, path)
				if err != nil {
					return nil, report, err
				}
				call := &geminiRenderFunctionCall{
					Name: name,
					Args: p.Arguments,
				}
				if !strings.HasPrefix(p.CallID, gcallPrefix) {
					call.ID = p.CallID
				}
				callNames[p.CallID] = name
				part := geminiRenderPart{FunctionCall: call}
				// Thought-signature rules (§13.3): a stored signature wins;
				// otherwise the first functionCall of each current-turn model
				// content gets the documented placeholder.
				if p.ThoughtSignature != "" {
					part.ThoughtSignature = new(p.ThoughtSignature)
				} else if context != nil && context.GeminiSignatures != nil {
					key := context.GeminiSignatures.Key(context.GeminiSignatureScope, p.CallID, p.Namespace, p.Name, p.Arguments)
					if sig, ok := context.GeminiSignatures.Get(key); ok {
						part.ThoughtSignature = new(sig)
					}
				}
				// Only the first call of a model content is signed.
				needsSignature := firstCall
				firstCall = false
				if part.ThoughtSignature == nil && isCurrentModel && needsSignature {
					if err := report.Lose(
						policy,
						FeatureGeminiThoughtSignaturePlaceholder,
						path,
						"no stored thought signature for this call; the documented skip_thought_signature_validator placeholder is sent (Google documents it for history the model did not produce)",
					); err != nil {
						return nil, report, err
					}
					placeholder := skipThoughtSignatureValidator
					if context != nil && context.GeminiSignaturePlaceholder != "" {
						placeholder = context.GeminiSignaturePlaceholder
					}
					part.ThoughtSignature = new(placeholder)
				}
				content.Parts = append(content.Parts, part)
			case CanonicalFunctionResult:
				name, ok := callNames[p.CallID]
				if !ok {
					return nil, report, fmt.Errorf(
						"turn %d part %d: function result references call %q with no earlier call in the request",
						i, j, p.CallID,
					)
				}
				resp := &geminiRenderFunctionResponse{Name: name}
				if !strings.HasPrefix(p.CallID, gcallPrefix) {
					resp.ID = p.CallID
				}
				var texts []string
				for k, nested := range p.Parts {
					switch n := nested.(type) {
					case CanonicalText:
						texts = append(texts, n.Text)
					case CanonicalRefusal:
						texts = append(texts, n.Text)
					default:
						if err := report.Lose(
							policy,
							FeatureToolResultMultimodalContent,
							fmt.Sprintf("%s.parts[%d]", path, k),
							"non-text tool-result content cannot be carried by a Gemini functionResponse",
						); err != nil {
							return nil, report, err
						}
					}
				}
				text := strings.Join(texts, "\n")
				var payload map[string]string
				if p.IsError {
					payload = map[string]string{"error": text}
				} else {
					payload = map[string]string{"output": text}
				}
				raw, err := json.Marshal(payload)
				if err != nil {
					return nil, report, err
				}
				resp.Response = raw
				if err := report.Note(
					FeatureGeminiFunctionResponseObject,
					path,
					"the functionResponse payload is carried as the {\"output\"|\"error\": text} object shape",
				); err != nil {
					return nil, report, err
				}
				content.Parts = append(content.Parts, geminiRenderPart{FunctionResponse: resp})
			default:
				return nil, report, fmt.Errorf("turn %d part %d has unsupported type %T", i, j, part)
			}
		}
		if len(content.Parts) == 0 {
			return nil, report, fmt.Errorf("turn %d has no content that this upstream can carry", i)
		}
		out.Contents = append(out.Contents, content)
	}
	if len(out.Contents) == 0 {
		return nil, report, errors.New("request has no contents")
	}

	// Tools.
	if len(request.Tools) > 0 {
		tools := make([]geminiRenderTool, 0, len(request.Tools))
		for i, tool := range request.Tools {
			decl := geminiRenderFunctionDeclaration{
				Name:                 tool.Name,
				Description:          tool.Description,
				ParametersJSONSchema: tool.JSONSchema,
			}
			if tool.Strict != nil && *tool.Strict {
				if err := report.Lose(
					policy,
					FeatureGeminiToolStrictness,
					fmt.Sprintf("tools[%d].strict", i),
					"Gemini enforces argument schemas only in VALIDATED function-calling mode, which also changes tool-choice semantics; per-tool strictness cannot be reproduced",
				); err != nil {
					return nil, report, err
				}
			}
			tools = append(tools, geminiRenderTool{FunctionDeclarations: []geminiRenderFunctionDeclaration{decl}})
		}
		out.Tools = tools
	}

	// Tool choice.
	if request.ToolChoice != nil {
		cfg := geminiRenderToolConfig{}
		switch request.ToolChoice.Mode {
		case "auto":
			cfg.FunctionCallingConfig.Mode = "AUTO"
		case "none":
			cfg.FunctionCallingConfig.Mode = "NONE"
		case "required":
			cfg.FunctionCallingConfig.Mode = "ANY"
		case "named":
			cfg.FunctionCallingConfig.Mode = "ANY"
			cfg.FunctionCallingConfig.AllowedFunctionNames = []string{request.ToolChoice.Name}
		default:
			return nil, report, fmt.Errorf("unsupported tool choice mode %q", request.ToolChoice.Mode)
		}
		out.ToolConfig = &cfg
	}

	// Parallel tool calls. Gemini's function-calling mode always allows
	// parallel calls, so a client's explicit disable cannot be honoured: with
	// tools declared the upstream may emit calls the client forbade, which is a
	// real and refusable loss. The two inert shapes (no tools, or a choice that
	// forbids every call) and an explicit "allowed" are Notes/no-ops, because
	// nothing is lost.
	if _, err := chargeParallelTools(
		request,
		false,
		"parallel_tool_calls",
		&report,
		policy,
	); err != nil {
		return nil, report, err
	}

	// Generation config.
	gen := &geminiRenderGenerationConfig{}
	anyGen := false
	if request.MaxOutputTokens != nil {
		gen.MaxOutputTokens = new(int64(*request.MaxOutputTokens))
		anyGen = true
	}
	if request.Temperature != nil {
		gen.Temperature = new(*request.Temperature)
		anyGen = true
	}
	if request.TopP != nil {
		gen.TopP = new(*request.TopP)
		anyGen = true
	}
	if request.TopK != nil {
		gen.TopK = new(int64(*request.TopK))
		anyGen = true
	}
	if len(request.StopSequences) > 0 {
		gen.StopSequences = request.StopSequences
		anyGen = true
	}
	if request.StructuredOutput != nil {
		mime := "application/json"
		gen.ResponseMimeType = &mime
		gen.ResponseJSONSchema = request.StructuredOutput.Schema
		anyGen = true
		if !request.StructuredOutput.Strict {
			if err := report.Note(
				FeatureGeminiStructuredOutputEnforced,
				"structured_output.strict",
				"the client asked for best-effort structured output, but Gemini constrains output to the schema in every case; enforcement is recorded",
			); err != nil {
				return nil, report, err
			}
		}
	}
	if anyGen {
		out.GenerationConfig = gen
	}

	if err := geminiControlLosses(request, policy, &report); err != nil {
		return nil, report, err
	}

	body, err := json.Marshal(out)
	if err != nil {
		return nil, report, err
	}
	return body, report, nil
}

// geminiSystemParts renders the system and developer turns for a target with
// one system instruction. They concatenate into one text part per canonical
// text part, in order. The position and role decisions are taken per turn
// through the helpers every other renderer uses.
func geminiSystemParts(request CanonicalRequest, policy LossPolicy, report *ConversionReport) ([]geminiRenderPart, error) {
	var systemParts []geminiRenderPart
	var contributing []int
	sawClientDialog := false
	// sawRetainedDialog tracks dialog turns the continuity store
	// reconstructed. A request-side gate polices CLIENT input, so a position
	// the client's own request never created must not be charged to it: a
	// client system turn physically following retained dialog is still the
	// client's own leading instruction.
	sawRetainedDialog := false
	for i, turn := range request.Turns {
		if turn.Role != CanonicalSystem && turn.Role != CanonicalDeveloper {
			if i < request.RetainedTurns {
				sawRetainedDialog = true
			} else {
				sawClientDialog = true
			}
			continue
		}
		path := fmt.Sprintf("turns[%d]", i)
		retained := i < request.RetainedTurns
		midDialog := sawClientDialog
		if retained {
			midDialog = sawRetainedDialog || sawClientDialog
		}
		// Render the turn's parts FIRST: a turn whose parts all took a drop
		// decision contributes nothing, so it occupies no position and takes
		// no role decision. Charging before knowing the contribution would
		// bill the client for a move that never happened.
		var turnParts []geminiRenderPart
		for j, part := range turn.Parts {
			partPath := fmt.Sprintf("%s.parts[%d]", path, j)
			switch p := part.(type) {
			case CanonicalText:
				// An empty text part carries no bytes; emitting it would put an
				// empty prompt part on the wire for content the client never
				// wrote.
				if p.Text == "" {
					continue
				}
				turnParts = append(turnParts, geminiRenderPart{Text: new(p.Text)})
			case CanonicalThinkingPart:
				// Marker-signature thinking is proxy-synthesized and scrubbed
				// before upstream rendering; a real signature is refused
				// centrally by ValidateCanonicalRequest. Either way nothing
				// renders, in every turn role.
				continue
			default:
				if err := report.Lose(
					policy,
					FeatureSystemNonTextContent,
					partPath,
					"non-text system prompt content cannot be expressed in Gemini's text-only systemInstruction",
				); err != nil {
					return nil, err
				}
			}
		}
		if len(turnParts) == 0 {
			continue
		}
		if midDialog {
			if err := chargePosition(
				request,
				i,
				FeatureMidConversationSystem,
				path,
				"a system turn after a dialog turn still moves into systemInstruction; its position is lost",
				report,
				policy,
			); err != nil {
				return nil, err
			}
		}
		if turn.Role == CanonicalDeveloper {
			if err := chargePosition(
				request,
				i,
				FeatureDeveloperRole,
				path,
				"Gemini's systemInstruction is role-neutral; the developer-role distinction is lost",
				report,
				policy,
			); err != nil {
				return nil, err
			}
		}
		systemParts = append(systemParts, turnParts...)
		contributing = append(contributing, i)
	}
	if err := chargeSystemTurnJoin(
		request,
		contributing,
		"systemInstruction",
		"multiple system turns consolidate into one Gemini systemInstruction",
		report,
		policy,
	); err != nil {
		return nil, err
	}
	return systemParts, nil
}

// geminiControlLosses decides the controls no Google request expresses.
func geminiControlLosses(request CanonicalRequest, policy LossPolicy, report *ConversionReport) error {
	// Metadata and request-side reasoning have no Gemini request field that
	// means the same thing. The reasoning decision is per ARM, because the arms
	// carry different intents: "adaptive" delegates the decision to the model,
	// which is exactly what Gemini does when thinkingConfig is absent, so it is a
	// Note; "enabled", "disabled" and "between_tools" assert something this
	// target cannot reproduce, so they are policy-gated. The display preference
	// is its own field with its own path, matching Chat and Responses.
	if len(request.Metadata) > 0 {
		if err := report.Lose(
			policy,
			FeatureMetadata,
			"metadata",
			"request metadata is not forwarded because the target provider does not accept it",
		); err != nil {
			return err
		}
	}
	if request.Thinking != nil {
		if request.Thinking.Display != "" {
			if err := report.Lose(
				policy,
				FeatureRequestReasoning,
				"thinking.display",
				"the thinking display preference cannot be reproduced by a Gemini request",
			); err != nil {
				return err
			}
		}
		if request.Thinking.BlockBinding != "" {
			if err := report.Lose(
				policy,
				FeatureRequestReasoning,
				"thinking.block_binding",
				"the thinking block-binding control cannot be reproduced by a Gemini request",
			); err != nil {
				return err
			}
		}
		switch request.Thinking.Type {
		case "adaptive":
			// Delegation to the model is the absence of thinkingConfig, which is
			// precisely what this renderer sends: nothing is lost.
			if err := report.Note(
				FeatureRequestReasoning,
				"thinking",
				"adaptive thinking maps to the absence of thinkingConfig: Gemini's own default IS the delegated decision",
			); err != nil {
				return err
			}
		case "enabled", "disabled", "between_tools":
			// A budget, an explicit no-thinking, or the between-tools shape is
			// a real intent this target cannot express, so an operator can
			// refuse it.
			if err := report.Lose(
				policy,
				FeatureRequestReasoning,
				"thinking",
				"request-side reasoning controls cannot be reproduced in a Gemini request (thinkingConfig is not mapped)",
			); err != nil {
				return err
			}
		}
	}
	return nil
}

// consumeGeminiTextSuffix removes the visible copy of a signed part's text.
// Clients may concatenate adjacent text parts or split a text into fragments;
// match the exact suffix across either shape, without crossing a signed part,
// a thought, or another content kind. A mismatch leaves the content untouched.
func consumeGeminiTextSuffix(parts []geminiRenderPart, text string) ([]geminiRenderPart, bool) {
	end := len(parts)
	for text != "" && end > 0 {
		part := parts[end-1]
		if part.Text == nil || part.ThoughtSignature != nil || part.Thought != nil {
			return parts, false
		}
		visible := *part.Text
		if len(visible) > len(text) {
			if !strings.HasSuffix(visible, text) {
				return parts, false
			}
			part.Text = new(visible[:len(visible)-len(text)])
			parts[end-1] = part
			return parts[:end], true
		}
		if !strings.HasSuffix(text, visible) {
			return parts, false
		}
		text = text[:len(text)-len(visible)]
		end--
	}
	if text != "" {
		return parts, false
	}
	return parts[:end], true
}
