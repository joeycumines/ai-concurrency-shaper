package transcode

// The DeepSeek/Qwen reasoning_content provider extension (field regression
// 2026-08-22): real open-weights gateways stream delta.reasoning_content and
// return message.reasoning_content on non-streaming completions. The strict
// chat wire decode rejected the field as unknown on BOTH surfaces — streams
// died with an SSE error event at TTFB and non-streaming completions became
// 502s that discarded finished generations. These tests pin the decode-side
// fix: reasoning_content mirrors the existing OpenRouter-style `reasoning`
// semantics exactly (ProviderReasoningText capability gates mapping to
// ordinary text; otherwise an approved loss or a typed rejection), identical
// mirrored spellings are deduplicated as aliases while a body carrying two
// conflicting non-empty spellings at once is a typed contradiction, and the
// extension bytes never reach rendered client output.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/openaichat"
)

// qwenReasoningChunkFrame is a byte-faithful qwen-style streaming chunk: the
// delta carries role and the DeepSeek/Qwen reasoning_content spelling.
const qwenReasoningChunkFrame = `{"id":"chatcmpl-q","object":"chat.completion.chunk","created":1710000000,"model":"qwen","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"let me think"},"finish_reason":null}]}`

// TestChatStreamChunkReasoningContentDecodes is the reproduce-or-fail pin for
// the observed stream failure: a chunk whose delta carries reasoning_content
// must decode through chatStreamChunkFromSSE (the strict shadow) instead of
// failing as an unknown field.
func TestChatStreamChunkReasoningContentDecodes(t *testing.T) {
	chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(qwenReasoningChunkFrame)})
	if err != nil {
		t.Fatalf("reasoning_content chunk rejected: %v", err)
	}
	if len(chunk.Choices) != 1 || chunk.Choices[0].Delta == nil {
		t.Fatalf("choices = %+v", chunk.Choices)
	}
	got := chunk.Choices[0].Delta.ReasoningContent
	if got == nil || *got != "let me think" {
		t.Fatalf("delta.reasoning_content = %v, want %q", got, "let me think")
	}

	// The wire type decodes the same value directly (honesty rule: assert,
	// never just accept).
	var probe openaichat.StreamChunk
	if err := json.Unmarshal([]byte(qwenReasoningChunkFrame), &probe); err != nil {
		t.Fatalf("wire chunk decode: %v", err)
	}
	if probe.Choices[0].Delta.ReasoningContent == nil ||
		*probe.Choices[0].Delta.ReasoningContent != "let me think" {
		t.Fatalf("wire delta.reasoning_content = %v", probe.Choices[0].Delta.ReasoningContent)
	}
}

// TestDecodeChatResponseReasoningContentMirrorsReasoning is the
// reproduce-or-fail pin for the observed non-stream failure: a completion
// whose message carries reasoning_content decodes end-to-end and follows the
// exact ProviderReasoningText semantics of message.reasoning.
func TestDecodeChatResponseReasoningContentMirrorsReasoning(t *testing.T) {
	body := []byte(`{
		"id":"x","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning_content":"deep think"}}]
	}`)

	// Wire type: the value decodes (honesty rule).
	var probe openaichat.Response
	if err := wire.Decode(body, &probe); err != nil {
		t.Fatalf("wire decode: %v", err)
	}
	if probe.Choices[0].Message.ChatAssistantMessage == nil ||
		probe.Choices[0].Message.ChatAssistantMessage.ReasoningContent == nil ||
		*probe.Choices[0].Message.ChatAssistantMessage.ReasoningContent != "deep think" {
		t.Fatalf("message.reasoning_content did not decode: %+v", probe.Choices[0].Message)
	}

	// Without the capability: the same typed rejection as message.reasoning,
	// naming the actual field.
	_, _, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{}, StrictLossPolicy(), nil)
	var unsupported *UnsupportedFeatureError
	if !errors.As(err, &unsupported) {
		t.Fatalf("err = %T %v, want *UnsupportedFeatureError", err, err)
	}
	if unsupported.Path != "choices[].message.reasoning_content" {
		t.Fatalf("path = %q, want choices[].message.reasoning_content", unsupported.Path)
	}

	// With the capability (a CLI default): mapped to ordinary text.
	response, report, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{ProviderReasoningText: true}, StrictLossPolicy(), nil)
	if err != nil {
		t.Fatalf("decode with capability: %v", err)
	}
	message, ok := response.Items[0].(*CanonicalMessageItem)
	if !ok {
		t.Fatalf("item = %T", response.Items[0])
	}
	found := false
	for _, part := range message.Parts {
		if text, ok := part.(CanonicalText); ok && text.Text == "deep think" {
			found = true
		}
	}
	if !found {
		t.Fatalf("reasoning_content text missing from parts: %+v", message.Parts)
	}

	// The mapping is the named provider_reasoning_text encoding, recorded
	// exactly once with the resolved field path and the detail shared with the
	// stream surface — a capability-on non-stream exchange is observable in the
	// exchange report (de-asymmetry).
	var mapped []ConversionLoss
	for _, loss := range report.Losses {
		if loss.Feature == FeatureProviderReasoningText {
			mapped = append(mapped, loss)
		}
	}
	if len(mapped) != 1 {
		t.Fatalf(
			"provider_reasoning_text records = %d, want exactly one: %+v",
			len(mapped),
			report.Losses,
		)
	}
	if mapped[0].Path != "choices[].message.reasoning_content" {
		t.Fatalf("note path = %q, want the resolved spelling path", mapped[0].Path)
	}
	if mapped[0].Detail != chatProviderReasoningMappedDetail {
		t.Fatalf("note detail = %q, want %q", mapped[0].Detail, chatProviderReasoningMappedDetail)
	}

	// The extension bytes never leak into a rendered client response.
	context := testExchangeContext()
	context.LossPolicy = LossPolicy{Allowed: map[Feature]struct{}{
		FeatureUsageUnknown:           {},
		FeatureUsageCacheReadUnknown:  {},
		FeatureUsageCacheWriteUnknown: {},
		FeatureUsageReasoningUnknown:  {},
	}}
	rendered, _, err := RenderMessagesResponse(response, context)
	if err != nil {
		t.Fatalf("RenderMessagesResponse: %v", err)
	}
	if strings.Contains(string(rendered), "reasoning_content") {
		t.Fatalf("client response leaks reasoning_content: %s", rendered)
	}
}

// TestChatStreamReasoningContentReportedOnce proves the reasoning_content
// spelling flows through the identical capability-gated block: TextDelta
// events with the capability (one Note per stream), one approved Lose entry
// without it, both reported under the actual field path.
func TestChatStreamReasoningContentReportedOnce(t *testing.T) {
	t.Run("loss without capability", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			LossPolicy{Allowed: map[Feature]struct{}{FeatureProviderReasoningText: {}}},
			ChatCapabilities{},
			"resp_1",
			"m",
			1,
			nil,
		)
		for i := range 3 {
			if _, err := state.Convert(chatChunk(t, ChatStreamDelta{ReasoningContent: new("think")}, nil)); err != nil {
				t.Fatalf("delta %d: %v", i, err)
			}
		}
		losses := state.report.Losses
		count := 0
		for _, loss := range losses {
			if loss.Feature == FeatureProviderReasoningText {
				count++
				if loss.Path != "choices[].delta.reasoning_content" {
					t.Fatalf("loss path = %q, want choices[].delta.reasoning_content", loss.Path)
				}
			}
		}
		if count != 1 {
			t.Fatalf("reasoning_content losses = %d, want exactly one", count)
		}
	})
	t.Run("text with capability", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{ProviderReasoningText: true},
			"resp_1",
			"m",
			1,
			nil,
		)
		events, err := state.Convert(chatChunk(t, ChatStreamDelta{Role: new("assistant"), ReasoningContent: new("think")}, nil))
		if err != nil {
			t.Fatal(err)
		}
		sawDelta := false
		for _, event := range events {
			if delta, ok := event.(ResponseTextDeltaEvent); ok && delta.Delta == "think" {
				sawDelta = true
			}
		}
		if !sawDelta {
			t.Fatalf("no text delta carrying the reasoning text among %d events", len(events))
		}
		for i := range 2 {
			if _, err := state.Convert(chatChunk(t, ChatStreamDelta{ReasoningContent: new(" more")}, nil)); err != nil {
				t.Fatalf("delta %d: %v", i, err)
			}
		}
		count := 0
		for _, entry := range state.report.Losses {
			if entry.Feature == FeatureProviderReasoningText {
				count++
				if entry.Path != "choices[].delta.reasoning_content" {
					t.Fatalf("note path = %q, want choices[].delta.reasoning_content", entry.Path)
				}
			}
		}
		if count != 1 {
			t.Fatalf("reasoning_content notes = %d, want exactly one per stream", count)
		}
	})
}

// TestChatStreamReasoningSpellingContradictionRejected pins that a delta
// carrying two conflicting non-empty reasoning spellings at once is corrupt
// upstream wire — two conflicting texts must never be merged or silently
// ordered.
func TestChatStreamReasoningSpellingContradictionRejected(t *testing.T) {
	frame := `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"reasoning":"a","reasoning_content":"b"},"finish_reason":null}]}`
	if _, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(frame)}); err != nil {
		assertChatStreamChunkWireError(t, err)
		return
	}
	// The SSE decode accepts both spellings individually present; the
	// contradiction surfaces when the state machine consumes the delta.
	state := newChatResponsesStreamState(
		testStreamContext(),
		StrictLossPolicy(),
		ChatCapabilities{ProviderReasoningText: true},
		"resp_1",
		"m",
		1,
		nil,
	)
	chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(frame)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Convert(chunk); err == nil {
		t.Fatal("expected contradiction rejection for reasoning + reasoning_content in one delta")
	} else {
		assertChatStreamChunkWireError(t, err)
	}
}

// TestDecodeChatResponseReasoningContradictionRejected pins the same
// contradiction rule on the non-streaming surface.
func TestDecodeChatResponseReasoningContradictionRejected(t *testing.T) {
	body := []byte(`{
		"id":"x","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning":"a","reasoning_content":"b"}}]
	}`)
	if _, _, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{ProviderReasoningText: true}, StrictLossPolicy(), nil); err == nil {
		t.Fatal("expected contradiction rejection for reasoning + reasoning_content in one message")
	}
}

// TestChatProviderReasoningCapabilityOffParity pins the de-asymmetry: a non-stream chat response carrying plaintext reasoning
// while the ProviderReasoningText capability is off now follows the STREAM
// disposition — an approved provider_reasoning_text loss with the reasoning
// dropped and the ordinary content still rendered, sharing the same loss
// detail text — instead of a hard local rejection. The clause matches the
// streaming surface's capability-off clause (same loss feature, same detail);
// the both-spellings contradiction stays a hard reject on both surfaces.
func TestChatProviderReasoningCapabilityOffParity(t *testing.T) {
	approved := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureProviderReasoningText: {},
	}}
	body := []byte(`{
		"id":"x","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning_content":"deep think"}}]
	}`)

	nonStream, report, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{}, approved, nil)
	if err != nil {
		t.Fatalf("decode with an approved provider_reasoning_text loss: %v", err)
	}
	// The reasoning is dropped; the ordinary content still renders.
	var found strings.Builder
	for _, part := range nonStream.Items[0].(*CanonicalMessageItem).Parts {
		if text, ok := part.(CanonicalText); ok {
			found.WriteString(text.Text)
		}
	}
	if found.String() != "answer" {
		t.Fatalf("non-stream items = %q, want only the answer with the reasoning dropped", found.String())
	}
	// The loss is recorded with the shared detail text.
	detail := ""
	path := ""
	lossCount := 0
	for _, loss := range report.Losses {
		if loss.Feature == FeatureProviderReasoningText {
			lossCount++
			detail = loss.Detail
			path = loss.Path
		}
	}
	if lossCount != 1 {
		t.Fatalf("provider_reasoning_text losses = %d (%+v), want exactly one", lossCount, report.Losses)
	}
	if detail != chatProviderReasoningDroppedDetail {
		t.Fatalf("loss detail = %q, want the shared %q", detail, chatProviderReasoningDroppedDetail)
	}
	if path != "choices[].message.reasoning_content" {
		t.Fatalf("loss path = %q, want choices[].message.reasoning_content", path)
	}

	// The streaming surface's capability-off clause records the same feature
	// with the same detail text (this is the disposition now shared).
	stream := newChatResponsesStreamState(
		testStreamContext(),
		approved,
		ChatCapabilities{},
		"resp_1",
		"m",
		1,
		nil,
	)
	if _, err := stream.Convert(chatChunk(t, ChatStreamDelta{ReasoningContent: new("deep think")}, nil)); err != nil {
		t.Fatalf("stream convert: %v", err)
	}
	streamDetail := ""
	streamCount := 0
	for _, loss := range stream.report.Losses {
		if loss.Feature == FeatureProviderReasoningText {
			streamCount++
			streamDetail = loss.Detail
		}
	}
	if streamCount != 1 {
		t.Fatalf("stream provider_reasoning_text losses = %d (%+v), want exactly one", streamCount, stream.report.Losses)
	}
	if streamCount == 1 && detail != streamDetail {
		t.Fatalf("non-stream detail %q != stream detail %q", detail, streamDetail)
	}

	// The both-spellings contradiction stays a hard reject on the non-stream
	// surface, exactly like the stream surface — an approved loss cannot waive
	// contradictory upstream wire.
	both := []byte(`{
		"id":"x","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning":"a","reasoning_content":"b"}}]
	}`)
	if _, _, err := DecodeChatResponseWithPolicy(both, ChatCapabilities{ProviderReasoningText: true}, approved, nil); err == nil {
		t.Fatal("non-stream accepted two reasoning spellings with an approved loss")
	}
}

// assertChatReasoningBothDetail asserts the error is the typed upstream-wire
// rejection carrying exactly the shared both-spellings detail — the
// de-asymmetrized single-constant disposition.
func assertChatReasoningBothDetail(t *testing.T, err error) {
	t.Helper()
	var wireErr *UpstreamWireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("err = %T %v, want *UpstreamWireError", err, err)
	}
	if wireErr.Cause == nil {
		t.Fatalf("cause = nil, want the shared both-detail %q", chatProviderReasoningBothDetail)
	}
	if wireErr.Cause.Error() != chatProviderReasoningBothDetail {
		t.Fatalf(
			"cause = %q, want the shared both-detail %q",
			wireErr.Cause.Error(),
			chatProviderReasoningBothDetail,
		)
	}
}

// TestChatReasoningBothDetailShared pins the de-asymmetry of the
// both-spellings contradiction as a single verbatim constant across both chat
// surfaces: a non-stream message carrying reasoning + reasoning_content and a
// stream delta carrying both are rejected with the exact same shared detail
// text (chatProviderReasoningBothDetail). A drift that splits the texts across
// the non-stream and stream paths fails.
func TestChatReasoningBothDetailShared(t *testing.T) {
	// Non-streaming chat surface: a message carrying both spellings.
	nonStream := []byte(`{
		"id":"x","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning":"a","reasoning_content":"b"}}]
	}`)
	_, _, err := DecodeChatResponseWithPolicy(nonStream, ChatCapabilities{ProviderReasoningText: true}, StrictLossPolicy(), nil)
	assertChatReasoningBothDetail(t, err)

	// Streaming chat surface: one delta carrying both spellings.
	frame := `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"reasoning":"a","reasoning_content":"b"},"finish_reason":null}]}`
	state := newChatResponsesStreamState(
		testStreamContext(),
		StrictLossPolicy(),
		ChatCapabilities{ProviderReasoningText: true},
		"resp_1",
		"m",
		1,
		nil,
	)
	chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(frame)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = state.Convert(chunk)
	assertChatReasoningBothDetail(t, err)
}

// TestChatAudioOutputRouting pins the directional routing for upstream chat
// audio output: the transcript maps to ordinary text with a Note, while the
// base64 data is an approved loss (or a rejection under the strict policy).
func TestChatAudioOutputRouting(t *testing.T) {
	body := []byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m",` +
		`"choices":[{"index":0,"finish_reason":"stop",` +
		`"message":{"role":"assistant","content":"hi",` +
		`"audio":{"id":"a1","data":"AAAA","expires_at":2,"transcript":"spoken hi"}}}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)

	// Audio data unapproved (strict, no loss): rejection.
	_, _, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{}, StrictLossPolicy(), nil)
	if _, ok := errors.AsType[*UnsupportedFeatureError](err); !ok {
		t.Fatalf("err = %T %v, want *UnsupportedFeatureError", err, err)
	}

	// Audio data approved: transcript text flows with a Note, data is lost
	// observably.
	policy := StrictLossPolicy()
	policy.Allowed[FeatureProviderAudioData] = struct{}{}
	response, report, err := DecodeChatResponseWithPolicy(body, ChatCapabilities{}, policy, nil)
	if err != nil {
		t.Fatalf("decode with approved loss: %v", err)
	}
	message, ok := response.Items[0].(*CanonicalMessageItem)
	if !ok {
		t.Fatalf("item = %T", response.Items[0])
	}
	found := false
	for _, part := range message.Parts {
		if text, ok := part.(CanonicalText); ok && text.Text == "spoken hi" {
			found = true
		}
	}
	if !found {
		t.Fatalf("audio transcript missing from parts: %+v", message.Parts)
	}
	sawNote, sawLoss := false, false
	for _, l := range report.Losses {
		if l.Feature == FeatureProviderAudioTranscript && l.Kind == NoteRecord {
			sawNote = true
		}
		if l.Feature == FeatureProviderAudioData && l.Kind == LossRecord {
			sawLoss = true
		}
	}
	if !sawNote {
		t.Error("provider_audio_transcript Note missing")
	}
	if !sawLoss {
		t.Error("provider_audio_data approved loss missing")
	}

	// A present-but-empty audio object is malformed upstream wire, never a
	// silent no-op.
	emptyBody := []byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m",` +
		`"choices":[{"index":0,"finish_reason":"stop",` +
		`"message":{"role":"assistant","content":"hi","audio":{"id":"","data":"","expires_at":0,"transcript":""}}}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	_, _, err = DecodeChatResponseWithPolicy(emptyBody, ChatCapabilities{}, permissiveLossPolicy(), nil)
	if _, ok := errors.AsType[*UpstreamWireError](err); !ok {
		t.Fatalf("empty audio object err = %T %v, want *UpstreamWireError", err, err)
	}
}

// Two reasoning deltas under provider_reasoning_thinking must record the
// provider-reasoning note exactly once per stream.
func TestChatStreamThinkingNoteIsOncePerStream(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(),
		permissiveLossPolicy(),
		ChatCapabilities{ProviderReasoningThinking: true},
		"resp_1",
		"gpt-4.1",
		1710000000,
		nil,
	)
	for i := range 3 {
		if _, err := state.Convert(chatChunk(t, ChatStreamDelta{Reasoning: new("think")}, nil)); err != nil {
			t.Fatalf("delta %d: %v", i, err)
		}
	}
	if n := countReportFeature(state.report, FeatureProviderReasoningText); n != 1 {
		t.Fatalf("thinking note recorded %d times, want exactly 1 (Dropped=%d): %+v",
			n, state.report.Dropped, state.report.Losses)
	}
}

// Reasoning summary deltas accumulate without a per-item bound and with a
// mislabeled exchange-total error: cumulative deltas past maxStreamAccumulatedBytes
// but under the exchange total must fail naming reasoning summary text.
func TestChatStreamReasoningSummaryBoundedPerItem(t *testing.T) {
	state := newChatResponsesStreamState(
		testStreamContext(),
		permissiveLossPolicy(),
		ChatCapabilities{ProviderReasoningThinking: true},
		"resp_1",
		"gpt-4.1",
		1710000000,
		nil,
	)
	// maxStreamAccumulatedBytes cumulative in ~64KiB deltas stays under the
	// 4MiB exchange total, so only the per-item bound can fire.
	chunk := strings.Repeat("x", 64<<10)
	var err error
	for i := 0; err == nil && i < 20; i++ {
		_, err = state.Convert(chatChunk(t, ChatStreamDelta{Reasoning: new(chunk)}, nil))
	}
	if err == nil {
		t.Fatal("oversized cumulative reasoning summary accepted")
	}
	var wireErr *UpstreamWireError
	if _, ok := asUpstreamWire(err, &wireErr); !ok {
		t.Fatalf("err = %T %v, want *UpstreamWireError", err, err)
	}
	if !strings.Contains(err.Error(), "reasoning summary") {
		t.Fatalf("error = %q, want it to name reasoning summary text", err.Error())
	}
}

// TestChatReasoningIdenticalAliasesAccepted verifies that when an upstream chat
// gateway mirrors identical plaintext reasoning into both `reasoning` and
// `reasoning_content` (as vLLM/OpenRouter/LiteLLM compatibility layers do),
// both non-streaming and streaming surfaces deduplicate the alias into a single
// logical reasoning field across every capability and loss-policy mode, while
// still rejecting any subsequent conflicting delta as corrupt upstream wire.
func TestChatReasoningIdenticalAliasesAccepted(t *testing.T) {
	nonStreamBody := []byte(`{
		"id":"x","object":"chat.completion","created":1,"model":"m",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning":"step by step","reasoning_content":"step by step"}}]
	}`)
	approved := LossPolicy{Allowed: map[Feature]struct{}{
		FeatureProviderReasoningText: {},
	}}

	t.Run("non_stream_thinking", func(t *testing.T) {
		resp, report, err := DecodeChatResponseWithPolicy(nonStreamBody, ChatCapabilities{ProviderReasoningThinking: true}, StrictLossPolicy(), nil)
		if err != nil {
			t.Fatalf("unexpected error for identical reasoning aliases: %v", err)
		}
		msg := chatReasoningSingleMessage(t, resp)
		if len(msg.Parts) != 2 {
			t.Fatalf("parts = %d (%+v), want 2 (thinking + text)", len(msg.Parts), msg.Parts)
		}
		thinking, ok := msg.Parts[0].(CanonicalThinkingPart)
		if !ok || thinking.Text != "step by step" || thinking.Signature != SyntheticThinkingSignature {
			t.Fatalf("parts[0] = %#v, want CanonicalThinkingPart(\"step by step\", SyntheticThinkingSignature)", msg.Parts[0])
		}
		text, ok := msg.Parts[1].(CanonicalText)
		if !ok || text.Text != "answer" {
			t.Fatalf("parts[1] = %#v, want CanonicalText(\"answer\")", msg.Parts[1])
		}
		rec := chatReasoningSingleRecord(t, report)
		if rec.Kind != NoteRecord {
			t.Fatalf("record kind = %v, want NoteRecord", rec.Kind)
		}
		if rec.Path != "choices[].message.reasoning_content" {
			t.Fatalf("path = %q, want choices[].message.reasoning_content", rec.Path)
		}
	})

	t.Run("non_stream_text", func(t *testing.T) {
		resp, report, err := DecodeChatResponseWithPolicy(nonStreamBody, ChatCapabilities{ProviderReasoningText: true}, StrictLossPolicy(), nil)
		if err != nil {
			t.Fatalf("unexpected error for identical reasoning aliases: %v", err)
		}
		msg := chatReasoningSingleMessage(t, resp)
		if len(msg.Parts) != 2 {
			t.Fatalf("parts = %d (%+v), want 2", len(msg.Parts), msg.Parts)
		}
		p0, ok0 := msg.Parts[0].(CanonicalText)
		p1, ok1 := msg.Parts[1].(CanonicalText)
		if !ok0 || !ok1 || p0.Text != "answer" || p1.Text != "step by step" {
			t.Fatalf("parts = %#v, want [CanonicalText(\"answer\") CanonicalText(\"step by step\")]", msg.Parts)
		}
		rec := chatReasoningSingleRecord(t, report)
		if rec.Kind != NoteRecord {
			t.Fatalf("record kind = %v, want NoteRecord", rec.Kind)
		}
		if rec.Path != "choices[].message.reasoning_content" {
			t.Fatalf("path = %q, want choices[].message.reasoning_content", rec.Path)
		}
		if rec.Detail != chatProviderReasoningMappedDetail {
			t.Fatalf("detail = %q, want %q", rec.Detail, chatProviderReasoningMappedDetail)
		}
	})

	t.Run("non_stream_capability_off_approved", func(t *testing.T) {
		resp, report, err := DecodeChatResponseWithPolicy(nonStreamBody, ChatCapabilities{}, approved, nil)
		if err != nil {
			t.Fatalf("unexpected error for identical reasoning aliases: %v", err)
		}
		msg := chatReasoningSingleMessage(t, resp)
		if len(msg.Parts) != 1 {
			t.Fatalf("parts = %d (%+v), want single answer text part", len(msg.Parts), msg.Parts)
		}
		text, ok := msg.Parts[0].(CanonicalText)
		if !ok || text.Text != "answer" {
			t.Fatalf("parts[0] = %#v, want CanonicalText(\"answer\")", msg.Parts[0])
		}
		rec := chatReasoningSingleRecord(t, report)
		if rec.Kind != LossRecord {
			t.Fatalf("record kind = %v, want LossRecord", rec.Kind)
		}
		if rec.Path != "choices[].message.reasoning_content" {
			t.Fatalf("path = %q, want choices[].message.reasoning_content", rec.Path)
		}
		if rec.Detail != chatProviderReasoningDroppedDetail {
			t.Fatalf("detail = %q, want %q", rec.Detail, chatProviderReasoningDroppedDetail)
		}
	})

	t.Run("non_stream_capability_off_strict", func(t *testing.T) {
		_, _, err := DecodeChatResponseWithPolicy(nonStreamBody, ChatCapabilities{}, StrictLossPolicy(), nil)
		assertChatReasoningUnsupported(t, err, "choices[].message.reasoning_content")
	})

	t.Run("non_stream_empty_alias", func(t *testing.T) {
		// A present-but-empty spelling counts as absent: the report names the
		// spelling that actually carried the text, in both directions.
		for _, body := range []string{
			`{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning":"","reasoning_content":"step by step"}}]}`,
			`{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning":"step by step","reasoning_content":""}}]}`,
		} {
			resp, report, err := DecodeChatResponseWithPolicy([]byte(body), ChatCapabilities{ProviderReasoningText: true}, StrictLossPolicy(), nil)
			if err != nil {
				t.Fatalf("unexpected error for empty alias: %v", err)
			}
			msg := chatReasoningSingleMessage(t, resp)
			var texts []string
			for _, part := range msg.Parts {
				if p, ok := part.(CanonicalText); ok {
					texts = append(texts, p.Text)
				}
			}
			if len(texts) != 2 || texts[1] != "step by step" {
				t.Fatalf("body %s: text parts = %q, want reasoning mapped once", body, texts)
			}
			rec := chatReasoningSingleRecord(t, report)
			wantPath := "choices[].message.reasoning_content"
			if strings.Contains(body, `"reasoning":"step by step","reasoning_content":""`) {
				wantPath = "choices[].message.reasoning"
			}
			if rec.Path != wantPath {
				t.Fatalf("body %s: path = %q, want %q", body, rec.Path, wantPath)
			}
		}
	})

	t.Run("stream_thinking", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{ProviderReasoningThinking: true},
			"resp_1",
			"m",
			1,
			nil,
		)
		var summary strings.Builder
		var text strings.Builder
		for _, deltaJSON := range []string{
			`{"reasoning":"step ","reasoning_content":"step "}`,
			`{"reasoning":"by step","reasoning_content":"by step"}`,
			`{"content":"answer"}`,
		} {
			events, err := state.Convert(chatReasoningAliasSSEChunk(t, deltaJSON))
			if err != nil {
				t.Fatalf("stream convert(%s): %v", deltaJSON, err)
			}
			for _, ev := range events {
				switch d := ev.(type) {
				case ResponseReasoningSummaryTextDeltaEvent:
					summary.WriteString(d.Delta)
				case ResponseTextDeltaEvent:
					text.WriteString(d.Delta)
				}
			}
		}
		if summary.String() != "step by step" {
			t.Fatalf("accumulated summary = %q, want %q", summary.String(), "step by step")
		}
		if text.String() != "answer" {
			t.Fatalf("accumulated text = %q, want %q", text.String(), "answer")
		}
		// The reasoning -> content transition closed the reasoning item
		// inline: two materialized items, reasoning completed with the full
		// summary, message carrying the answer.
		if len(state.items) != 2 {
			t.Fatalf("items = %d, want 2 (reasoning + message)", len(state.items))
		}
		reasoning, ok := state.items[0].item.(*ResponsesReasoningOutputItem)
		if !ok {
			t.Fatalf("items[0] = %T, want *ResponsesReasoningOutputItem", state.items[0].item)
		}
		if reasoning.Status != ResponsesItemCompleted {
			t.Fatalf("reasoning status = %v, want %v", reasoning.Status, ResponsesItemCompleted)
		}
		if len(reasoning.Summary) != 1 || reasoning.Summary[0].Text != "step by step" {
			t.Fatalf("reasoning summary = %+v, want single \"step by step\"", reasoning.Summary)
		}
		rec := chatReasoningSingleRecord(t, state.report)
		if rec.Kind != NoteRecord {
			t.Fatalf("record kind = %v, want NoteRecord", rec.Kind)
		}
		if rec.Path != "choices[].delta.reasoning_content" {
			t.Fatalf("path = %q, want choices[].delta.reasoning_content", rec.Path)
		}
	})

	t.Run("stream_text", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{ProviderReasoningText: true},
			"resp_1",
			"m",
			1,
			nil,
		)
		var text strings.Builder
		for _, deltaJSON := range []string{
			`{"reasoning":"step ","reasoning_content":"step "}`,
			`{"reasoning":"by step","reasoning_content":"by step"}`,
			`{"content":" answer"}`,
		} {
			events, err := state.Convert(chatReasoningAliasSSEChunk(t, deltaJSON))
			if err != nil {
				t.Fatalf("stream convert(%s): %v", deltaJSON, err)
			}
			for _, ev := range events {
				switch d := ev.(type) {
				case ResponseTextDeltaEvent:
					text.WriteString(d.Delta)
				case ResponseReasoningSummaryTextDeltaEvent:
					t.Fatalf("unexpected reasoning summary delta %q under ProviderReasoningText", d.Delta)
				}
			}
		}
		if text.String() != "step by step answer" {
			t.Fatalf("accumulated text = %q, want %q", text.String(), "step by step answer")
		}
		rec := chatReasoningSingleRecord(t, state.report)
		if rec.Kind != NoteRecord {
			t.Fatalf("record kind = %v, want NoteRecord", rec.Kind)
		}
		if rec.Path != "choices[].delta.reasoning_content" {
			t.Fatalf("path = %q, want choices[].delta.reasoning_content", rec.Path)
		}
		if rec.Detail != chatProviderReasoningMappedDetail {
			t.Fatalf("detail = %q, want %q", rec.Detail, chatProviderReasoningMappedDetail)
		}
	})

	t.Run("stream_capability_off_approved", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			approved,
			ChatCapabilities{},
			"resp_1",
			"m",
			1,
			nil,
		)
		var text strings.Builder
		for i, deltaJSON := range []string{
			`{"reasoning":"step ","reasoning_content":"step "}`,
			`{"reasoning":"by step","reasoning_content":"by step","content":"answer"}`,
		} {
			events, err := state.Convert(chatReasoningAliasSSEChunk(t, deltaJSON))
			if err != nil {
				t.Fatalf("stream convert(%s): %v", deltaJSON, err)
			}
			for _, ev := range events {
				switch d := ev.(type) {
				case ResponseTextDeltaEvent:
					text.WriteString(d.Delta)
				case ResponseReasoningSummaryTextDeltaEvent:
					t.Fatalf("unexpected reasoning summary delta %q with capability off", d.Delta)
				}
			}
			if i == 0 && len(state.items) != 0 {
				t.Fatalf("items after reasoning-only delta = %d, want 0", len(state.items))
			}
		}
		if text.String() != "answer" {
			t.Fatalf("accumulated text = %q, want %q", text.String(), "answer")
		}
		// The loss is recorded exactly once per stream, never once per delta.
		rec := chatReasoningSingleRecord(t, state.report)
		if rec.Kind != LossRecord {
			t.Fatalf("record kind = %v, want LossRecord", rec.Kind)
		}
		if rec.Path != "choices[].delta.reasoning_content" {
			t.Fatalf("path = %q, want choices[].delta.reasoning_content", rec.Path)
		}
		if rec.Detail != chatProviderReasoningDroppedDetail {
			t.Fatalf("detail = %q, want %q", rec.Detail, chatProviderReasoningDroppedDetail)
		}
	})

	t.Run("stream_capability_off_strict", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"m",
			1,
			nil,
		)
		_, err := state.Convert(chatReasoningAliasSSEChunk(t, `{"reasoning":"step by step","reasoning_content":"step by step"}`))
		assertChatReasoningUnsupported(t, err, "choices[].delta.reasoning_content")
	})

	t.Run("stream_conflict_after_identical", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{ProviderReasoningThinking: true},
			"resp_1",
			"m",
			1,
			nil,
		)
		if _, err := state.Convert(chatReasoningAliasSSEChunk(t, `{"reasoning":"step ","reasoning_content":"step "}`)); err != nil {
			t.Fatalf("first identical delta: %v", err)
		}
		// A successful dedup does not disarm later contradiction rejection.
		_, err := state.Convert(chatReasoningAliasSSEChunk(t, `{"reasoning":"branch A","reasoning_content":"branch B"}`))
		assertChatReasoningBothDetail(t, err)
	})
}

// chatReasoningSingleMessage returns the response's single message item,
// failing the test on any other shape.
func chatReasoningSingleMessage(t *testing.T, resp CanonicalResponse) *CanonicalMessageItem {
	t.Helper()
	if len(resp.Items) != 1 {
		t.Fatalf("items = %d, want 1 (%+v)", len(resp.Items), resp.Items)
	}
	msg, ok := resp.Items[0].(*CanonicalMessageItem)
	if !ok {
		t.Fatalf("item = %T, want *CanonicalMessageItem", resp.Items[0])
	}
	return msg
}

// chatReasoningSingleRecord returns the report's single
// provider_reasoning_text record, failing on any other count.
func chatReasoningSingleRecord(t *testing.T, report ConversionReport) ConversionLoss {
	t.Helper()
	var matches []ConversionLoss
	for _, entry := range report.Losses {
		if entry.Feature == FeatureProviderReasoningText {
			matches = append(matches, entry)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("provider_reasoning_text records = %d, want 1 (%+v)", len(matches), report.Losses)
	}
	return matches[0]
}

// chatReasoningAliasSSEChunk decodes a raw SSE frame carrying the given delta
// JSON through the real stream wire parser.
func chatReasoningAliasSSEChunk(t *testing.T, deltaJSON string) ChatStreamResponse {
	t.Helper()
	frame := `{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` + deltaJSON + `,"finish_reason":null}]}`
	chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(frame)})
	if err != nil {
		t.Fatalf("chatStreamChunkFromSSE(%s): %v", deltaJSON, err)
	}
	return chunk
}

// assertChatReasoningUnsupported asserts the error is a local
// *UnsupportedFeatureError naming the field path — never an
// *UpstreamWireError, which would falsely trip the circuit breaker.
func assertChatReasoningUnsupported(t *testing.T, err error, wantPath string) {
	t.Helper()
	if _, ok := errors.AsType[*UpstreamWireError](err); ok {
		t.Fatalf("err = %T %v, must not be *UpstreamWireError for identical reasoning aliases", err, err)
	}
	var unsupported *UnsupportedFeatureError
	if !errors.As(err, &unsupported) {
		t.Fatalf("err = %T %v, want *UnsupportedFeatureError", err, err)
	}
	if unsupported.Path != wantPath {
		t.Fatalf("path = %q, want %q", unsupported.Path, wantPath)
	}
}

func asUpstreamWire(err error, target **UpstreamWireError) (error, bool) {
	for err != nil {
		if w, ok := err.(*UpstreamWireError); ok {
			*target = w
			return err, true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return err, false
		}
		err = u.Unwrap()
	}
	return err, false
}

// TestChatThinkTagDuplicateStripped proves a leading think span that repeats
// the reasoning field is removed from content with a Note, while raw think
// content without a reasoning field passes unchanged.
func TestChatThinkTagDuplicateStripped(t *testing.T) {
	for name, tc := range map[string]struct {
		reasoning *string
		content   string
		want      string
		stripped  bool
	}{
		"duplicate": {new("hidden"), "<think>hidden</think>answer", "answer", true},
		"mismatch":  {new("other"), " thinkinghidden</think>answer", "</think>answer", false},
		"raw only":  {nil, " thinkinghidden</think>answer", " thinkinghidden</think>answer", false},
	} {
		t.Run(name, func(t *testing.T) {
			got, stripped := stripDuplicatedThink(tc.content, derefString(tc.reasoning))
			if stripped != tc.stripped {
				t.Fatalf("stripped = %v, want %v", stripped, tc.stripped)
			}
			if tc.stripped && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestProbeThinkSplitsAcrossDeltas proves the stream think probe holds a
// partial span, strips the complete duplicate, then releases the answer.
func TestProbeThinkSplitsAcrossDeltas(t *testing.T) {
	s := &chatResponsesStreamState{}
	s.reasoningSeen.WriteString("hidden")
	emitted := ""
	for _, fragment := range []string{openThinkTag + "hid", "den" + closeThinkTag, "answer"} {
		emitted += s.probeThink(fragment, false)
	}
	if emitted != "answer" {
		t.Fatalf("emitted = %q, want answer", emitted)
	}
	if !s.thinkDuplicate {
		t.Fatal("the duplicate span was not recorded")
	}

	// A mismatching span is released as ordinary content.
	mismatch := &chatResponsesStreamState{}
	mismatch.reasoningSeen.WriteString("other")
	if got := mismatch.probeThink("hidden", false); got != "hidden" {
		t.Fatalf("mismatch released %q, want the raw content", got)
	}
	if mismatch.thinkDuplicate {
		t.Fatal("a mismatch was recorded as a duplicate")
	}
}

// TestChatReasoningReplayMode proves the mode captures the assistant reasoning
// into a sealed record and restores it as the outbound provider member, while
// off drops it with a loss.
func TestChatReasoningReplayMode(t *testing.T) {
	body := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",` +
		`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning_content":"hidden"}}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	codec := mustEphemeralCodec(t)
	context := &ExchangeContext{
		IDs:                 NewExchangeIDs(),
		LossPolicy:          allLossesPolicy(),
		ReasoningCodec:      codec,
		ChatReasoningReplay: "reasoning_content",
		Capabilities:        ChatCapabilities{ProviderReasoningText: true},
	}
	response, report, err := DecodeChatResponseWithPolicy([]byte(body), context.Capabilities, context.LossPolicy, context.ToolNames)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	facts, err := chatReplayFacts([]byte(body))
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	if err := sealChatReasoning(&response, facts, context, &report); err != nil {
		t.Fatalf("seal: %v", err)
	}
	var token string
	for _, item := range response.Items {
		reasoning, ok := item.(*CanonicalReasoningItem)
		if !ok {
			continue
		}
		var carrier struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(reasoning.Raw, &carrier); err == nil {
			token = carrier.EncryptedContent
		}
	}
	if token == "" {
		t.Fatalf("no sealed carrier in %+v", response.Items)
	}
	family, data, err := openArtifact(t, codec, ExchangeScope{}, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningChatReasoningText {
		t.Fatalf("family = %q, want chat_reasoning_text", family)
	}

	// The replayed record becomes the outbound provider member.
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role: CanonicalAssistant,
		Parts: []CanonicalPart{
			CanonicalText{Text: "answer"},
			CanonicalReasoning{Kind: family, Data: data},
		},
	}}}
	rendered, _, err := RenderChatRequest(request, context, context.Capabilities)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(rendered), `"reasoning_content":"hidden"`) {
		t.Fatalf("the reasoning was not restored: %s", rendered)
	}

	// Off emits no non-standard member and records the loss.
	off := *context
	off.ChatReasoningReplay = "off"
	rendered, offReport, err := RenderChatRequest(request, &off, off.Capabilities)
	if err != nil {
		t.Fatalf("off render: %v", err)
	}
	if strings.Contains(string(rendered), "reasoning_content") {
		t.Fatalf("off emitted a provider reasoning member: %s", rendered)
	}
	recorded := false
	for _, loss := range offReport.Losses {
		recorded = recorded || loss.Feature == FeatureAuthenticatedThinking
	}
	if !recorded {
		t.Fatalf("off dropped the record silently: %+v", offReport.Losses)
	}
}

// TestChatReasoningDetailsReplay proves the structured array is sealed as one
// canonical document and restored onto the outbound assistant message only in
// its own mode.
func TestChatReasoningDetailsReplay(t *testing.T) {
	details := `[{"type":"reasoning.text","index":0,"text":"step"}]`
	body := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",` +
		`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"answer","reasoning_details":` + details + `}}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	codec := mustEphemeralCodec(t)
	context := &ExchangeContext{
		IDs:                 NewExchangeIDs(),
		LossPolicy:          allLossesPolicy(),
		ReasoningCodec:      codec,
		ChatReasoningReplay: "reasoning_details",
		Capabilities:        ChatCapabilities{},
	}
	response, report, err := DecodeChatResponseWithPolicy([]byte(body), context.Capabilities, context.LossPolicy, context.ToolNames)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	facts, err := chatReplayFacts([]byte(body))
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	if len(facts.ReasoningDetails) == 0 {
		t.Fatal("the details were not captured")
	}
	if err := sealChatReasoning(&response, facts, context, &report); err != nil {
		t.Fatalf("seal: %v", err)
	}
	var token string
	for _, item := range response.Items {
		reasoning, ok := item.(*CanonicalReasoningItem)
		if !ok {
			continue
		}
		var carrier struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(reasoning.Raw, &carrier); err == nil {
			token = carrier.EncryptedContent
		}
	}
	family, data, err := openArtifact(t, codec, ExchangeScope{}, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningChatReasoningDetails {
		t.Fatalf("family = %q", family)
	}
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalText{Text: "answer"}, CanonicalReasoning{Kind: family, Data: data}},
	}}}
	rendered, _, err := RenderChatRequest(request, context, context.Capabilities)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(rendered), `"reasoning_details":`) {
		t.Fatalf("the details were not restored: %s", rendered)
	}
}

// TestChatReplayFactsLossInModeOff proves a reasoning extension the strict
// decoder accepted but the facts reader cannot parse is one observable loss in
// mode off, and fatal in a replay mode that needs it.
func TestChatReplayFactsLossInModeOff(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"role":"assistant","content":"hi","reasoning_details":["\ud800"]}}]}`)
	for _, tc := range []struct {
		mode    string
		wantErr bool
	}{
		{mode: ""},
		{mode: "reasoning_details", wantErr: true},
	} {
		context := &ExchangeContext{ChatReasoningReplay: tc.mode, LossPolicy: allLossesPolicy()}
		var report ConversionReport
		_, ok, err := chatReplayFactsOrLoss(body, context, &report)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("mode %q accepted a malformed extension", tc.mode)
			}
			continue
		}
		if err != nil || ok {
			t.Fatalf("mode %q: ok=%v err=%v", tc.mode, ok, err)
		}
		if !reportHasAt(report, FeatureProviderReasoningText, "choices[].message") {
			t.Fatalf("mode %q recorded no loss: %+v", tc.mode, report.Losses)
		}
	}
}

// TestChatExtraContentSignatureReplay proves a Gemini-compat thought signature
// is sealed, restored onto the outbound call, and written into the signature
// store at logical completion.
func TestChatExtraContentSignatureReplay(t *testing.T) {
	body := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m",` +
		`"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,` +
		`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},` +
		`"extra_content":{"google":{"thought_signature":"opaque-sig"}}}]}}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	codec := mustEphemeralCodec(t)
	store := NewGeminiSignatureStore(GeminiSignatureConfig{})
	context := &ExchangeContext{
		IDs:                 NewExchangeIDs(),
		LossPolicy:          allLossesPolicy(),
		ReasoningCodec:      codec,
		ChatReasoningReplay: "google_extra_content",
		GeminiSignatures:    store,
	}
	response, report, err := DecodeChatResponseWithPolicy([]byte(body), context.Capabilities, context.LossPolicy, context.ToolNames)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	facts, err := chatReplayFacts([]byte(body))
	if err != nil {
		t.Fatalf("facts: %v", err)
	}
	if err := sealChatReasoning(&response, facts, context, &report); err != nil {
		t.Fatalf("seal: %v", err)
	}

	// The call signature is deferred until the exchange succeeds, then
	// committed at logical completion.
	storedKey := store.Key(context.GeminiSignatureScope, "call_1", "", "lookup", json.RawMessage(`{}`))
	if _, ok := store.Get(storedKey); ok {
		t.Fatal("the call signature was stored before the exchange completed")
	}
	if calls := response.Source.GeminiCallSignatures; len(calls) != 1 || calls[0].CallID != "call_1" || calls[0].Signature != "opaque-sig" {
		t.Fatalf("deferred signatures = %v; want the call signature", calls)
	}
	handler := &TranscodeHandler{cfg: HandlerConfig{GeminiSignatures: store}}
	handler.storeGeminiCallSignatures(context, response)
	if got, ok := store.Get(storedKey); !ok || got != "opaque-sig" {
		t.Fatalf("store = %q, %v; want the call signature", got, ok)
	}

	// The record restores onto the replayed call.
	var family reasoningFamily
	var data []byte
	for _, item := range response.Items {
		reasoningItem, ok := item.(*CanonicalReasoningItem)
		if !ok {
			continue
		}
		var carrier struct {
			EncryptedContent string `json:"encrypted_content"`
		}
		if err := json.Unmarshal(reasoningItem.Raw, &carrier); err != nil {
			continue
		}
		openedFamily, openedData, err := openArtifact(t, codec, ExchangeScope{}, carrier.EncryptedContent)
		if err != nil {
			t.Fatal(err)
		}
		family, data = openedFamily, openedData
	}
	if family != reasoningChatExtraContentSignature {
		t.Fatalf("family = %q", family)
	}
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role: CanonicalAssistant,
		Parts: []CanonicalPart{
			CanonicalFunctionCall{CallID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)},
			CanonicalReasoning{Kind: family, Data: data},
		},
	}}}
	rendered, _, err := RenderChatRequest(request, context, context.Capabilities)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(rendered), `"thought_signature":"opaque-sig"`) {
		t.Fatalf("the signature was not restored: %s", rendered)
	}
}

// TestChatStreamReasoningReplay proves a streamed reasoning text seals into one
// carrier item at the finish.
func TestChatStreamReasoningReplay(t *testing.T) {
	ctx := testStreamContext()
	ctx.ReasoningCodec = mustEphemeralCodec(t)
	ctx.ChatReasoningReplay = "reasoning_content"
	state := newChatResponsesStreamState(ctx, allLossesPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	stream := sseChatChunk(`{"reasoning_content":"hidden "}`, "") +
		sseChatChunk(`{"reasoning_content":"reasoning"}`, "stop")
	for frame := range strings.SplitSeq(strings.TrimSpace(stream), "\n\n") {
		chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(strings.TrimPrefix(frame, "data: "))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := state.Convert(chunk); err != nil {
			t.Fatal(err)
		}
	}
	found := false
	for _, item := range state.items {
		if reasoning, ok := item.item.(*ResponsesReasoningOutputItem); ok && reasoning.EncryptedContent != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no sealed reasoning carrier: %+v", state.items)
	}
}

// TestChatExtraContentPlaceholderFallback proves a call with neither a restored
// signature nor a store entry gets the documented placeholder, with its loss.
func TestChatExtraContentPlaceholderFallback(t *testing.T) {
	context := &ExchangeContext{
		IDs:                 NewExchangeIDs(),
		LossPolicy:          allLossesPolicy(),
		ChatReasoningReplay: "google_extra_content",
	}
	request := CanonicalRequest{Turns: []CanonicalTurn{
		{Role: CanonicalUser, Parts: []CanonicalPart{CanonicalText{Text: "hi"}}},
		{
			Role:  CanonicalAssistant,
			Parts: []CanonicalPart{CanonicalFunctionCall{CallID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)}},
		},
	}}
	rendered, report, err := RenderChatRequest(request, context, context.Capabilities)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(rendered), `"thought_signature":"skip_thought_signature_validator"`) {
		t.Fatalf("the placeholder was not sent: %s", rendered)
	}
	recorded := false
	for _, loss := range report.Losses {
		recorded = recorded || loss.Feature == FeatureGeminiThoughtSignaturePlaceholder
	}
	if !recorded {
		t.Fatalf("the placeholder was not recorded: %+v", report.Losses)
	}
}

// TestChatStreamReasoningDetailsMerged proves streamed details fragments merge
// by index into one sealed record.
func TestChatStreamReasoningDetailsMerged(t *testing.T) {
	codec := mustEphemeralCodec(t)
	ctx := testStreamContext()
	ctx.ReasoningCodec = codec
	ctx.ChatReasoningReplay = "reasoning_details"
	state := newChatResponsesStreamState(ctx, allLossesPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
	stream := sseChatChunk(`{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"hel"}]}`, "") +
		sseChatChunk(`{"reasoning_details":[{"type":"reasoning.text","index":0,"text":"lo"}]}`, "stop")
	for frame := range strings.SplitSeq(strings.TrimSpace(stream), "\n\n") {
		chunk, err := chatStreamChunkFromSSE(SSEEvent{Data: []byte(strings.TrimPrefix(frame, "data: "))})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := state.Convert(chunk); err != nil {
			t.Fatal(err)
		}
	}
	var token string
	for _, item := range state.items {
		if reasoning, ok := item.item.(*ResponsesReasoningOutputItem); ok && reasoning.EncryptedContent != "" {
			token = string(reasoning.EncryptedContent)
		}
	}
	if token == "" {
		t.Fatalf("no sealed details carrier: %+v", state.items)
	}
	family, data, err := openArtifact(t, codec, ExchangeScope{}, token)
	if err != nil {
		t.Fatal(err)
	}
	if family != reasoningChatReasoningDetails {
		t.Fatalf("family = %q", family)
	}
	if !strings.Contains(string(data), `"text":"hello"`) {
		t.Fatalf("the fragments were not merged: %s", data)
	}
}

// TestChatReplayCarrierNeverInterruptsAnOpenToolCall is the regression for the
// sealed reasoning carrier's placement: in every replay mode it must not be
// emitted while a tool-use block is still open (the Messages client rejects a
// reasoning item inside an open block and the turn dies with an SSE error
// terminal). The carrier is held until the terminal release, after the item
// closures, so the tool call and the terminal both reach the client.
func TestChatReplayCarrierNeverInterruptsAnOpenToolCall(t *testing.T) {
	frames := []string{
		`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think","reasoning":"think","reasoning_details":[{"type":"reasoning.text","index":0,"text":"think","format":"deepseek"}]},"finish_reason":null}]}`,
		`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":null}]}`,
		`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	for _, mode := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
		t.Run(mode, func(t *testing.T) {
			ctx := testStreamContext()
			ctx.ChatReasoningReplay = mode
			policy := permissiveLossPolicy()
			policy.Allowed[FeatureProviderReasoningText] = struct{}{}
			policy.Allowed[FeatureAuthenticatedThinking] = struct{}{}
			chat := newChatResponsesStreamState(ctx, policy, ChatCapabilities{}, "resp_1", "m", 1, nil)
			anthropic := newAnthropicResponsesStreamState(ctx, policy, ChatCapabilities{}, "msg_1", "m", 1)
			converter := newChatToAnthropicConverter(chat, anthropic)
			var out strings.Builder
			for i, f := range frames {
				batch, err := converter.Convert(SSEEvent{Data: []byte(f)})
				if err != nil {
					t.Fatalf("frame %d: %v", i, err)
				}
				for _, e := range batch.Events {
					out.WriteString(string(e.Data))
				}
			}
			batch, err := converter.Convert(SSEEvent{Data: []byte("[DONE]")})
			if err != nil {
				t.Fatalf("DONE: %v", err)
			}
			for _, e := range batch.Events {
				out.WriteString(string(e.Data))
			}
			stream := out.String()
			if strings.Contains(stream, `"type":"error"`) {
				t.Fatalf("error terminal in %s stream: %q", mode, stream)
			}
			if !strings.Contains(stream, `"type":"tool_use"`) {
				t.Fatalf("missing tool_use block in %s stream: %q", mode, stream)
			}
			if !strings.Contains(stream, `"type":"message_stop"`) {
				t.Fatalf("missing terminal in %s stream: %q", mode, stream)
			}
		})
	}
}

// TestChatStreamHeldReasoningReachesTheRecord proves reasoning held behind an
// incomplete tool call is part of the sealed replay record: it is released
// only after the seal, so the record must read it from the held deltas.
func TestChatStreamHeldReasoningReachesTheRecord(t *testing.T) {
	ctx := testStreamContext()
	codec := mustEphemeralCodec(t)
	ctx.ReasoningCodec = codec
	ctx.ChatReasoningReplay = "reasoning_content"
	policy := permissiveLossPolicy()
	policy.Allowed[FeatureProviderReasoningText] = struct{}{}
	state := newChatResponsesStreamState(ctx, policy, ChatCapabilities{}, "resp_1", "m", 1, nil)
	chunks := []ChatStreamResponse{
		chatChunk(t, ChatStreamDelta{ToolCalls: []ChatToolCallDelta{{
			Index: new(0), ID: new("call_1"), Type: new("function"),
			Function: ChatToolCallFunction{Name: new("f"), Arguments: ""},
		}}}, nil),
		chatChunk(t, ChatStreamDelta{ReasoningContent: new("held-reasoning")}, nil),
		chatChunk(t, ChatStreamDelta{}, new("tool_calls")),
	}
	var all []ResponsesSSEEvent
	for i, chunk := range chunks {
		events, err := state.Convert(chunk)
		if err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
		all = append(all, events...)
	}
	held, ok := state.releaseTerminal()
	if !ok {
		t.Fatal("no held terminal")
	}
	all = append(all, held...)
	var token string
	for _, e := range all {
		raw, err := json.Marshal(e)
		if err != nil {
			continue
		}
		var probe struct {
			Item struct {
				EncryptedContent *string `json:"encrypted_content"`
			} `json:"item"`
		}
		if json.Unmarshal(raw, &probe) == nil && probe.Item.EncryptedContent != nil && *probe.Item.EncryptedContent != "" {
			token = *probe.Item.EncryptedContent
		}
	}
	if token == "" {
		t.Fatal("no sealed reasoning carrier was emitted")
	}
	family, artifact, err := openArtifact(t, codec, ctx.reasoningScope(), token)
	if err != nil {
		t.Fatalf("open carrier: %v", err)
	}
	if family != reasoningChatReasoningText || !strings.Contains(string(artifact), "held-reasoning") {
		t.Fatalf("record = %s %s, want the held reasoning text", family, artifact)
	}
}

// TestChatReasoningDetailsMergeFailures proves each malformed merge path is a
// typed upstream wire error, never a silent default: an entry whose index is
// not a number, a non-string identity member, and a shared index that disagrees
// on one.
func TestChatReasoningDetailsMergeFailures(t *testing.T) {
	for name, fragments := range map[string][]string{
		"non-numeric index":     {`[{"index":"0","text":"x"}]`},
		"non-string type":       {`[{"index":0,"type":5}]`},
		"identity disagreement": {`[{"index":0,"id":"a"}]`, `[{"index":0,"id":"b"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testStreamContext()
			ctx.ChatReasoningReplay = "reasoning_details"
			state := newChatResponsesStreamState(ctx, allLossesPolicy(), ChatCapabilities{}, "resp_1", "m", 1, nil)
			var err error
			for _, fragment := range fragments {
				if _, err = state.Convert(chatChunk(t, ChatStreamDelta{ReasoningDetails: json.RawMessage(fragment)}, nil)); err != nil {
					break
				}
			}
			if err == nil {
				t.Fatal("malformed reasoning_details accepted")
			}
		})
	}
}

// TestChatExtraContentStoreFallback proves a replayed call whose carrier was
// stripped still gets its stored Gemini-compat signature from the bounded
// store, with no placeholder loss.
func TestChatExtraContentStoreFallback(t *testing.T) {
	store := NewGeminiSignatureStore(GeminiSignatureConfig{})
	const scope = "exchange-scope"
	store.Put(store.Key(scope, "call_1", "", "lookup", json.RawMessage(`{}`)), "stored-signature")
	context := &ExchangeContext{
		IDs:                  NewExchangeIDs(),
		LossPolicy:           allLossesPolicy(),
		ChatReasoningReplay:  "google_extra_content",
		GeminiSignatures:     store,
		GeminiSignatureScope: scope,
	}
	request := CanonicalRequest{Turns: []CanonicalTurn{{
		Role:  CanonicalAssistant,
		Parts: []CanonicalPart{CanonicalFunctionCall{CallID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)}},
	}}}
	rendered, report, err := RenderChatRequest(request, context, context.Capabilities)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(rendered), `"thought_signature":"stored-signature"`) {
		t.Fatalf("the stored signature was not restored: %s", rendered)
	}
	for _, loss := range report.Losses {
		if loss.Feature == FeatureGeminiThoughtSignaturePlaceholder {
			t.Fatalf("placeholder recorded despite a store hit: %+v", report.Losses)
		}
	}
}

// TestChatLegacyThinkSpanDuplicateIsNoted proves a deepseek-legacy reply whose
// leading think span repeats the reasoning field is absorbed with one named
// Note and without duplicating the visible answer, on both the batch and
// stream decoders.
func TestChatLegacyThinkSpanDuplicateIsNoted(t *testing.T) {
	capabilities := ChatCapabilities{ProviderReasoningThinking: true}
	policy := allLossesPolicy()
	countDuplicateNotes := func(t *testing.T, report ConversionReport) int {
		t.Helper()
		count := 0
		for _, loss := range report.Losses {
			if loss.Kind == NoteRecord && strings.Contains(loss.Detail, "chat_think_tag_duplicate") {
				count++
			}
		}
		return count
	}

	// The content repeats the reasoning inside a leading think span - the
	// shape llama-server's deepseek-legacy format emits. The delimiters are
	// JSON escapes so the fixture states them exactly once.
	body := []byte(`{"id":"x","object":"chat.completion","created":1,"model":"m",` +
		`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"\u003cthink\u003ewhy\u003c/think\u003eVisible.","reasoning_content":"why"}}]}`)
	response, report, err := DecodeChatResponseWithPolicy(body, capabilities, policy, nil)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	message, ok := response.Items[0].(*CanonicalMessageItem)
	if !ok {
		t.Fatalf("item = %T, want the assistant message", response.Items[0])
	}
	text := ""
	for _, part := range message.Parts {
		if value, ok := part.(CanonicalText); ok {
			text += value.Text
		}
	}
	if text != "Visible." {
		t.Fatalf("text = %q, want the duplicated think span stripped", text)
	}
	if got := countDuplicateNotes(t, report); got != 1 {
		t.Fatalf("duplicate notes = %d, want exactly one: %+v", got, report.Losses)
	}

	state := newChatResponsesStreamState(
		testStreamContext(), policy, capabilities, "resp_1", "gpt-4.1", 1710000000, nil,
	)
	var visible strings.Builder
	convert := func(delta ChatStreamDelta, finish *string) {
		t.Helper()
		events, err := state.Convert(chatChunk(t, delta, finish))
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		for _, event := range events {
			if value, ok := event.(ResponseTextDeltaEvent); ok {
				visible.WriteString(value.Delta)
			}
		}
	}
	convert(ChatStreamDelta{ReasoningContent: new("why")}, nil)
	convert(ChatStreamDelta{Content: new("<" + "think>" + "why" + "</" + "think>")}, nil)
	convert(ChatStreamDelta{Content: new("Visible.")}, new("stop"))
	if got := visible.String(); got != "Visible." {
		t.Fatalf("streamed text = %q, want the duplicated think span stripped", got)
	}
	if got := countDuplicateNotes(t, state.report); got != 1 {
		t.Fatalf("streamed duplicate notes = %d, want exactly one: %+v", got, state.report.Losses)
	}
}
