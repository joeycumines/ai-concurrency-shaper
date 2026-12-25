package transcode

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminigeneratecontent"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

// InteractionsRequestFacts carries the request facts the handler needs after
// decoding; they have no place in the canonical request.
type InteractionsRequestFacts struct {
	// Summaries is generation_config.thinking_summaries asking for them.
	Summaries bool
	// Previous is previous_interaction_id.
	Previous string
	// NoStore is an explicit store:false.
	NoStore bool
}

// DecodeInteractionsRequest decodes a Gemini Interactions create request into
// the canonical request. Every member the canonical form cannot carry is an
// approved, observable loss under policy or a rejection.
func DecodeInteractionsRequest(body []byte, policy LossPolicy) (DecodeResult, InteractionsRequestFacts, error) {
	var result DecodeResult
	var facts InteractionsRequestFacts
	req, err := geminiinteractions.DecodeRequest(body)
	if err != nil {
		return result, facts, err
	}
	d := interactionsDecoder{policy: policy, report: &result.Report}
	if err := d.request(req, &result, &facts); err != nil {
		return result, facts, err
	}
	return result, facts, ValidateCanonicalRequest(result.Request)
}

type interactionsDecoder struct {
	policy LossPolicy
	report *ConversionReport
}

func (d *interactionsDecoder) lose(feature Feature, path, detail string) error {
	return d.report.Lose(d.policy, feature, path, detail)
}

func (d *interactionsDecoder) request(req geminiinteractions.Request, result *DecodeResult, facts *InteractionsRequestFacts) error {
	out := &result.Request
	// Each of these asks for something other than one reply from one model.
	for _, member := range []struct {
		name    string
		present bool
	}{
		{"agent", req.Agent != nil},
		{"agent_config", req.AgentConfig != nil},
		{"environment", req.Environment != nil},
		{"webhook_config", req.WebhookConfig != nil},
		{"cached_content", req.CachedContent != nil},
		{"background", req.Background != nil && *req.Background},
	} {
		if member.present {
			return &UnsupportedFeatureError{Protocol: "interactions", Path: member.name, Feature: member.name}
		}
	}
	if req.Model == "" {
		return errors.New("model is required")
	}
	out.ClientModel = req.Model
	if req.ContinuationToken != nil {
		// A continuation handle is opaque state of the upstream that issued
		// it; it is carried and only forwarded to a matching upstream.
		if err := json.Unmarshal(req.ContinuationToken, &out.ContinuationToken); err != nil {
			return errors.New("continuation_token must be a string")
		}
	}
	if req.Stream != nil {
		result.StreamSet, out.Stream = true, *req.Stream
	}
	facts.Previous = derefString(req.PreviousInteractionID)
	facts.NoStore = req.Store != nil && !*req.Store
	for _, control := range []struct {
		name    string
		feature Feature
		present bool
	}{
		{"service_tier", FeatureRequestServiceTier, req.ServiceTier != nil},
		{"safety_settings", FeatureGeminiSafetySettings, req.SafetySettings != nil},
		{"store", FeatureGeminiRequestControls, req.Store != nil && *req.Store},
	} {
		if control.present {
			if err := d.lose(control.feature, control.name, "request control is not forwarded"); err != nil {
				return err
			}
		}
	}
	for _, modality := range req.ResponseModalities {
		if modality != "text" {
			return &UnsupportedFeatureError{Protocol: "interactions", Path: "response_modalities", Feature: modality}
		}
	}
	out.Metadata = req.Labels
	if text := derefString(req.SystemInstruction); text != "" {
		out.Turns = append(out.Turns, CanonicalTurn{
			Role: CanonicalSystem, Parts: []CanonicalPart{CanonicalText{Text: text}},
		})
		result.InstructionTurns = 1
	}
	if err := d.input(req.Input, out); err != nil {
		return err
	}
	if err := d.tools(req.Tools, out); err != nil {
		return err
	}
	if err := d.generation(req.GenerationConfig, out, facts); err != nil {
		return err
	}
	return d.responseFormat(req, out)
}

// input reads the four forms: a string, one content, contents, and steps.
func (d *interactionsDecoder) input(raw json.RawMessage, out *CanonicalRequest) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("input is required")
	}
	user := func(contents []geminiinteractions.Content) error {
		parts, err := d.contents("input", contents)
		if err == nil && len(parts) > 0 {
			out.Turns = append(out.Turns, CanonicalTurn{Role: CanonicalUser, Parts: parts})
		}
		return err
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := wire.Decode(trimmed, &text); err != nil {
			return fmt.Errorf("input: %w", err)
		}
		return user([]geminiinteractions.Content{{Type: "text", Text: &text}})
	case '{':
		var content geminiinteractions.Content
		if err := wire.Decode(trimmed, &content); err != nil {
			return fmt.Errorf("input: %w", err)
		}
		return user([]geminiinteractions.Content{content})
	case '[':
	default:
		return errors.New("input must be a string, a content, contents or steps")
	}
	var kinds []struct {
		Type string `json:"type"`
	}
	if err := wire.DecodeTolerant(trimmed, &kinds); err != nil {
		return fmt.Errorf("input: %w", err)
	}
	if len(kinds) > 0 && geminiinteractions.ContentType(kinds[0].Type) {
		var contents []geminiinteractions.Content
		if err := wire.Decode(trimmed, &contents); err != nil {
			return fmt.Errorf("input: %w", err)
		}
		return user(contents)
	}
	var steps []geminiinteractions.Step
	if err := wire.Decode(trimmed, &steps); err != nil {
		return fmt.Errorf("input: %w", err)
	}
	if len(steps) == 0 {
		return errors.New("input has no steps")
	}
	for i, step := range steps {
		if err := d.step(fmt.Sprintf("input[%d]", i), step, out); err != nil {
			return err
		}
	}
	return nil
}

func (d *interactionsDecoder) step(path string, step geminiinteractions.Step, out *CanonicalRequest) error {
	assistant := func(parts ...CanonicalPart) {
		for _, part := range parts {
			out.Turns = appendAssistantPart(out.Turns, part)
		}
	}
	switch step.Type {
	case "user_input":
		parts, err := d.contents(path+".content", step.Content)
		if err == nil && len(parts) > 0 {
			out.Turns = append(out.Turns, CanonicalTurn{Role: CanonicalUser, Parts: parts})
		}
		return err
	case "model_output":
		if step.Error != nil {
			return fmt.Errorf("%s: a model_output with an error cannot be replayed", path)
		}
		parts, err := d.contents(path+".content", step.Content)
		assistant(parts...)
		return err
	case "thought":
		if isReasoningEnvelope(step.Signature) {
			assistant(CanonicalReasoning{Token: step.Signature})
			return nil
		}
		if step.Signature == "" && len(step.Summary) == 0 {
			return nil
		}
		return d.lose(FeatureGeminiThoughtSignature, path, "a thought cannot be replayed to another provider")
	case "function_call":
		if err := d.loseSignature(path, step.Signature); err != nil {
			return err
		}
		arguments := step.Arguments
		if absent(arguments) {
			arguments = json.RawMessage("{}")
		}
		if _, err := wire.JSONObject(string(arguments)); err != nil {
			return fmt.Errorf("%s.arguments must be a JSON object", path)
		}
		assistant(CanonicalFunctionCall{CallID: step.ID, Name: step.Name, Arguments: arguments})
		return nil
	case "function_result":
		if err := d.loseSignature(path, step.Signature); err != nil {
			return err
		}
		parts, err := d.result(path, step.Result)
		if err != nil {
			return err
		}
		out.Turns = appendFunctionResultTurn(out.Turns, CanonicalFunctionResult{CallID: step.CallID, IsError: step.IsError, Parts: parts})
		return nil
	}
	return d.lose(FeatureGeminiProviderTools, path, "a step of a provider-executed tool cannot be replayed to another provider")
}

// loseSignature decides a signature the client sent on a call, a result or a
// content. The proxy issues signatures on thoughts only, so it is another
// provider's.
func (d *interactionsDecoder) loseSignature(path, signature string) error {
	if signature == "" {
		return nil
	}
	return d.lose(FeatureGeminiThoughtSignature, path+".signature", "the signature is not replayed")
}

// result reads a tool result: a string, an object, or contents.
func (d *interactionsDecoder) result(path string, raw json.RawMessage) ([]CanonicalPart, error) {
	trimmed := bytes.TrimSpace(raw)
	switch {
	case len(trimmed) > 0 && trimmed[0] == '"':
		var text string
		if err := wire.Decode(trimmed, &text); err != nil {
			return nil, fmt.Errorf("%s.result: %w", path, err)
		}
		return []CanonicalPart{CanonicalText{Text: text}}, nil
	case len(trimmed) > 0 && trimmed[0] == '[':
		var contents []geminiinteractions.Content
		if err := wire.Decode(trimmed, &contents); err != nil {
			return nil, fmt.Errorf("%s.result: %w", path, err)
		}
		var parts []CanonicalPart
		for i, content := range contents {
			if content.Type == "function" {
				if err := d.lose(FeatureGeminiProviderTools, fmt.Sprintf("%s.result[%d]", path, i),
					"a tool definition in a result cannot be replayed to another provider"); err != nil {
					return nil, err
				}
				continue
			}
			converted, err := d.content(fmt.Sprintf("%s.result[%d]", path, i), content)
			if _, media := errors.AsType[*geminiMediaError](err); media {
				// The tool already ran, so refusing would end the conversation.
				if err := d.lose(FeatureToolResultMultimodalContent, path, "media without a portable form is replaced by a marker"); err != nil {
					return nil, err
				}
				converted = CanonicalText{Text: "[" + cmp.Or(content.MimeType, content.Type) + " content not forwarded]"}
			} else if err != nil {
				return nil, err
			}
			parts = append(parts, converted)
		}
		return parts, nil
	}
	if _, err := wire.JSONObject(string(trimmed)); err != nil {
		return nil, fmt.Errorf("%s.result must be a string, an object or contents", path)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return nil, err
	}
	if err := d.report.Note(FeatureGeminiFunctionResponseJSON, path+".result", "the result object is carried as compact JSON text"); err != nil {
		return nil, err
	}
	return []CanonicalPart{CanonicalText{Text: buf.String()}}, nil
}

func (d *interactionsDecoder) contents(path string, contents []geminiinteractions.Content) (parts []CanonicalPart, err error) {
	for i, content := range contents {
		part, err := d.content(fmt.Sprintf("%s[%d]", path, i), content)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func (d *interactionsDecoder) content(path string, content geminiinteractions.Content) (CanonicalPart, error) {
	if err := d.loseSignature(path, derefString(content.Signature)); err != nil {
		return nil, err
	}
	if content.Type == "text" {
		if content.Annotations != nil {
			if err := d.lose(FeatureRequestCitations, path+".annotations", "text annotations are not replayed"); err != nil {
				return nil, err
			}
		}
		return CanonicalText{Text: *content.Text}, nil
	}
	if content.Resolution != nil || content.Processing != nil {
		if err := d.lose(FeatureGeminiPartMetadata, path, "media settings are not forwarded"); err != nil {
			return nil, err
		}
	}
	if content.URI != "" {
		switch content.Type {
		case "image":
			return CanonicalImage{MediaType: content.MimeType, URL: content.URI}, nil
		case "document":
			return CanonicalDocument{MediaType: content.MimeType, URL: content.URI}, nil
		}
		return nil, &geminiMediaError{path: path, mimeType: content.MimeType}
	}
	media := geminiDecoder{policy: d.policy, report: d.report}
	return media.inlineData(path, geminigeneratecontent.Blob{MimeType: content.MimeType, Data: content.Data})
}

func (d *interactionsDecoder) tools(tools []geminiinteractions.Tool, out *CanonicalRequest) error {
	for i, tool := range tools {
		path := fmt.Sprintf("tools[%d]", i)
		if tool.Type != "function" {
			if err := d.lose(FeatureGeminiProviderTools, path, "a provider-executed tool is not forwarded"); err != nil {
				return err
			}
			continue
		}
		if tool.DeferLoading != nil && *tool.DeferLoading || tool.ShortDescription != nil {
			if err := d.report.Note(FeatureGeminiProviderTools, path, "a deferred tool is sent with the request, in full"); err != nil {
				return err
			}
		}
		schema := tool.Parameters
		if absent(schema) {
			schema = geminiEmptyObjectSchema
		} else if _, err := wire.JSONObject(string(schema)); err != nil {
			return fmt.Errorf("%s.parameters must be a JSON object", path)
		}
		out.Tools = append(out.Tools, CanonicalTool{Name: tool.Name, Description: tool.Description, JSONSchema: schema})
	}
	return nil
}

func (d *interactionsDecoder) generation(cfg *geminiinteractions.GenerationConfig, out *CanonicalRequest, facts *InteractionsRequestFacts) error {
	if cfg == nil {
		return nil
	}
	for _, member := range []struct {
		name string
		raw  geminiinteractions.Raw
	}{
		{"speech_config", cfg.SpeechConfig}, {"image_config", cfg.ImageConfig},
		{"video_config", cfg.VideoConfig}, {"transcription_config", cfg.TranscriptConfig},
	} {
		if member.raw != nil {
			return &UnsupportedFeatureError{Protocol: "interactions", Path: "generation_config." + member.name, Feature: member.name}
		}
	}
	out.Temperature, out.TopP, out.StopSequences = cfg.Temperature, cfg.TopP, cfg.StopSequences
	if cfg.MaxOutputTokens != nil {
		if *cfg.MaxOutputTokens <= 0 {
			return errors.New("generation_config.max_output_tokens must be positive")
		}
		out.MaxOutputTokens = cfg.MaxOutputTokens
	}
	if cfg.Seed != nil {
		if err := d.lose(FeatureGeminiGenerationControls, "generation_config.seed", "generation control is not forwarded"); err != nil {
			return err
		}
	}
	if cfg.ThinkingLevel != nil {
		if err := d.lose(FeatureRequestReasoning, "generation_config.thinking_level", "thinking configuration is not forwarded"); err != nil {
			return err
		}
	}
	if cfg.ThinkingSummaries != nil {
		switch *cfg.ThinkingSummaries {
		case "auto":
			facts.Summaries = true
		case "none":
		default:
			return fmt.Errorf("generation_config.thinking_summaries %q is not supported", *cfg.ThinkingSummaries)
		}
	}
	return d.toolChoice(cfg.ToolChoice, out)
}

func (d *interactionsDecoder) toolChoice(raw json.RawMessage, out *CanonicalRequest) error {
	if absent(raw) {
		return nil
	}
	const path = "generation_config.tool_choice"
	var mode string
	var names []string
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) {
		if err := wire.Decode(raw, &mode); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	} else {
		var cfg geminiinteractions.ToolChoiceConfig
		if err := wire.Decode(raw, &cfg); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if cfg.AllowedTools == nil {
			return nil
		}
		mode, names = cfg.AllowedTools.Mode, cfg.AllowedTools.Tools
	}
	switch {
	case mode == "any" && len(names) == 1:
		out.ToolChoice = &CanonicalToolChoice{Mode: "named", Name: names[0]}
	case len(names) > 0:
		return fmt.Errorf("%s: allowed_tools is supported only as one tool with mode any", path)
	case mode == "any":
		out.ToolChoice = &CanonicalToolChoice{Mode: "required"}
	case mode == "auto" || mode == "none":
		out.ToolChoice = &CanonicalToolChoice{Mode: mode}
	default:
		return fmt.Errorf("%s mode %q is not supported", path, mode)
	}
	return nil
}

// absent reports an optional member that is missing or null.
func absent(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// responseFormat reads structured output: a text format, or the bare schema
// that response_mime_type goes with.
func (d *interactionsDecoder) responseFormat(req geminiinteractions.Request, out *CanonicalRequest) error {
	if req.ResponseMimeType != nil && *req.ResponseMimeType != "application/json" && *req.ResponseMimeType != "text/plain" {
		return fmt.Errorf("response_mime_type %q is not supported", *req.ResponseMimeType)
	}
	raw := json.RawMessage(bytes.TrimSpace(req.ResponseFormat))
	if absent(raw) {
		if req.ResponseMimeType != nil && *req.ResponseMimeType == "application/json" {
			return errors.New("response_mime_type requests JSON output without a schema")
		}
		return nil
	}
	if raw[0] == '[' {
		var formats []json.RawMessage
		if err := wire.Decode(raw, &formats); err != nil || len(formats) != 1 {
			return errors.New("response_format: exactly one format is supported")
		}
		raw = formats[0]
	}
	members, err := wire.JSONObject(string(raw))
	if err != nil {
		return errors.New("response_format must be an object")
	}
	var kind string
	_ = json.Unmarshal(members["type"], &kind)
	schema := json.RawMessage(raw)
	switch kind {
	case "audio", "image", "video":
		return &UnsupportedFeatureError{Protocol: "interactions", Path: "response_format.type", Feature: kind}
	case "text":
		var format geminiinteractions.TextFormat
		if err := wire.Decode(raw, &format); err != nil {
			return fmt.Errorf("response_format: %w", err)
		}
		if absent(format.Schema) {
			if format.MimeType == "application/json" {
				return errors.New("response_format requests JSON output without a schema")
			}
			return nil
		}
		schema = format.Schema
	}
	if _, err := wire.JSONObject(string(schema)); err != nil {
		return errors.New("response_format schema must be an object")
	}
	out.StructuredOutput = &CanonicalStructuredOutput{Name: "response", Schema: schema, Strict: true}
	return nil
}
