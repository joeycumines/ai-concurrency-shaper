package transcode

import (
	"encoding/json"
	"strings"
)

// derefStr returns the value of s, or "" when s is nil.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// nonEmpty reports whether a presence-aware string pointer carries a
// non-empty value: the provider reasoning spellings (reasoning and
// reasoning_content) treat present-but-empty exactly like absent, matching
// the stream delta idiom.
func nonEmpty(s *string) bool {
	return s != nil && *s != ""
}

// chatProviderReasoningDroppedDetail is the single loss detail reported when
// provider plaintext reasoning must be dropped because the
// ProviderReasoningText capability is not enabled. One constant, shared
// verbatim by the non-stream and stream chat surfaces, so a capability-off
// exchange produces observably identical loss text through both conversion
// paths (de-asymmetry).
const chatProviderReasoningDroppedDetail = "provider reasoning is dropped because the provider_reasoning_text capability is not enabled"

// chatProviderReasoningMappedDetail is the single note detail reported when
// provider plaintext reasoning maps to ordinary text under the enabled
// ProviderReasoningText capability. One constant, shared verbatim by the
// non-stream and stream chat surfaces, so a capability-on exchange produces
// observably identical note text through both conversion paths (de-asymmetry).
const chatProviderReasoningMappedDetail = "provider reasoning maps to ordinary text (provider_reasoning_text encoding)"

// chatProviderReasoningBothDetail is the single error detail reported when a
// chat response carries two conflicting provider reasoning spellings at once (a
// non-stream message or one stream delta carrying non-empty `reasoning` and
// `reasoning_content` with different text) — the contradiction that is never an
// ordered merge. Identical mirrored values are deduplicated as aliases. One
// constant, shared verbatim by the non-stream and stream chat surfaces, so the
// conflicting-spellings disposition has exactly one spelling across both
// conversion paths (de-asymmetry).
const chatProviderReasoningBothDetail = "chat response carries conflicting reasoning and reasoning_content"

// resolveChatReasoningSpelling resolves the two provider spellings of chat
// plaintext reasoning — `reasoning_content` (the DeepSeek/Qwen convention)
// and `reasoning` (OpenRouter / newer vLLM style) — into a single text and its
// wire path. They are one logical field shared by the non-stream and stream
// chat surfaces, so the resolution invariant has exactly one implementation.
// A present-but-empty value counts as absent. Gateways that mirror the same
// reasoning text into both `reasoning` and `reasoning_content` for client
// compatibility are deduplicated cleanly (returning `reasoning_content` once);
// two non-empty spellings with different values are contradictory upstream wire
// and reported by returning empty text with conflict set. "Identical" means
// byte-identical: trailing-whitespace or Unicode-normalization differences are
// conflicts, never merged. The returned `reasoning_content` path is
// deterministic — either path names a field that was present and carried the
// identical text. On the streaming surface the comparison is per delta,
// matching the pre-existing per-delta contradiction rule: a delta is a
// fragment, and cross-delta deduplication would require buffering the whole
// stream. The caller supplies the per-surface report paths and owns the
// surface-specific rejection/encoding decision.
func resolveChatReasoningSpelling(
	reasoning, reasoningContent *string,
	reasoningPath, reasoningContentPath string,
) (text, path string, conflict bool) {
	switch {
	case nonEmpty(reasoning) && nonEmpty(reasoningContent):
		if *reasoning == *reasoningContent {
			return *reasoningContent, reasoningContentPath, false
		}
		return "", "", true
	case nonEmpty(reasoningContent):
		return *reasoningContent, reasoningContentPath, false
	case nonEmpty(reasoning):
		return *reasoning, reasoningPath, false
	}
	return "", "", false
}

// The think tag delimiters, spelled once.
const (
	openThinkTag  = "<" + "think>"
	closeThinkTag = "</" + "think>"
)

// stripDuplicatedThink removes a leading think span from content when it
// byte-equals the resolved reasoning text: llama-server's deepseek-legacy
// format repeats the reasoning inside content. Raw think content with no
// reasoning field is ordinary content and never reaches here.
func stripDuplicatedThink(content, reasoning string) (string, bool) {
	if reasoning == "" {
		return content, false
	}
	if rest, ok := strings.CutPrefix(content, openThinkTag+reasoning+closeThinkTag); ok {
		return rest, true
	}
	return content, false
}

// stripDuplicatedThinkFromParts rewrites the first text part, reporting
// whether it stripped a duplicated span.
func stripDuplicatedThinkFromParts(parts []CanonicalPart, reasoning string) ([]CanonicalPart, bool) {
	for i, part := range parts {
		text, ok := part.(CanonicalText)
		if !ok {
			continue
		}
		if rest, stripped := stripDuplicatedThink(text.Text, reasoning); stripped {
			parts[i] = CanonicalText{Text: rest}
			return parts, true
		}
		return parts, false
	}
	return parts, false
}

// probeThink buffers leading content until a duplicated think span is
// decided: held while the content is still a prefix of the span, stripped when
// it spans, released as content otherwise. final settles an undecided probe.
func (s *chatResponsesStreamState) probeThink(content string, final bool) string {
	if s.thinkDecided {
		return content
	}
	if s.reasoningSeen.Len() == 0 {
		// Nothing to duplicate: raw think content is ordinary content, and so
		// is whatever was held before the reasoning outgrew its bound.
		s.thinkDecided = true
		probe := s.thinkProbe.String() + content
		s.thinkProbe.Reset()
		return probe
	}
	s.thinkProbe.WriteString(content)
	probe := s.thinkProbe.String()
	full := openThinkTag + s.reasoningSeen.String() + closeThinkTag
	switch {
	case !final && strings.HasPrefix(full, probe):
		return ""
	case strings.HasPrefix(probe, full):
		s.thinkDecided, s.thinkDuplicate = true, true
		s.thinkProbe.Reset()
		return probe[len(full):]
	default:
		s.thinkDecided = true
		s.thinkProbe.Reset()
		return probe
	}
}

// emitProbedText passes content through the think probe and emits what it
// releases, noting a stripped duplicate.
func (s *chatResponsesStreamState) emitProbedText(content string, final bool) ([]ResponsesSSEEvent, error) {
	text := s.probeThink(content, final)
	if s.thinkDuplicate {
		s.thinkDuplicate = false
		if err := s.report.Note(FeatureProviderReasoningText, "choices[].delta.content",
			"chat_think_tag_duplicate: a leading think span duplicated the reasoning field and was stripped"); err != nil {
			return nil, err
		}
	}
	if text == "" {
		return nil, nil
	}
	// Reasoning may have resumed while the content was held.
	events, err := s.closeOpenReasoningItem()
	if err != nil {
		return nil, err
	}
	emitted, err := s.emitText(text)
	if err != nil {
		return nil, err
	}
	return append(events, emitted...), nil
}

// settleThinkProbe releases content still held by the think probe, before an
// item that arrived after it opens.
func (s *chatResponsesStreamState) settleThinkProbe() ([]ResponsesSSEEvent, error) {
	if s.thinkProbe.Len() == 0 {
		return nil, nil
	}
	return s.emitProbedText("", true)
}

// googleThoughtSignature reads extra_content.google.thought_signature.
func googleThoughtSignature(raw json.RawMessage) string {
	var extra struct {
		Google struct {
			ThoughtSignature string `json:"thought_signature"`
		} `json:"google"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &extra) != nil {
		return ""
	}
	return extra.Google.ThoughtSignature
}

// chatReplayMode returns the active chat replay mode, or empty for off.
func (c *ExchangeContext) chatReplayMode() string {
	if c == nil || c.ChatReasoningReplay == "" || c.ChatReasoningReplay == "off" {
		return ""
	}
	return c.ChatReasoningReplay
}
