package transcode

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// TestChatStreamTerminalRelease proves the release rules of the held chat
// terminal: the [DONE] sentinel releases it, and an upstream that ends after
// a finishing chunk without the sentinel is released on EOF — every semantic
// terminal already arrived, so refusing would misreport a real completion —
// with the quirk recorded as an ungated note. A stream that ends WITHOUT any
// finish_reason is still a typed upstream truncation: the client receives an
// error event and the exchange is never reported as a successful completion.
func TestChatStreamTerminalRelease(t *testing.T) {
	finishChunk := `{"id":"c","object":"chat.completion.chunk","created":1710000000,"model":"gpt-4.1","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`
	// A finish chunk that opened no items is a legitimate zero-output
	// completion: the held terminal is empty but must still be pinned to the
	// [DONE] sentinel.
	emptyFinishChunk := `{"id":"c","object":"chat.completion.chunk","created":1710000000,"model":"gpt-4.1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`

	t.Run("state finalize without done releases and notes", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		if _, err := state.Convert(ChatStreamResponse{
			ID:      "c",
			Object:  "chat.completion.chunk",
			Created: 1710000000,
			Model:   "gpt-4.1",
			Choices: []ChatChoice{{
				Index:        0,
				Delta:        &ChatStreamDelta{Content: new("hi")},
				FinishReason: new("stop"),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		events, err := state.FinalizeEOF()
		if err != nil {
			t.Fatalf("EOF after finish = %v, want a clean release", err)
		}
		released := false
		for _, event := range events {
			if event.EventType() == "response.completed" {
				released = true
			}
		}
		if !released {
			t.Fatalf("released events lack response.completed: %+v", events)
		}
		if !reportHasFeature(state.report, FeatureMissingStreamSentinel) {
			t.Fatal("the missing-sentinel note is not recorded")
		}
	})

	t.Run("reader releases on EOF after finish without done", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		converter := newChatToResponsesConverter(state)
		reader := newConvertingReaderWithLimits(
			NewSSEReaderWithLimits(strings.NewReader(
				"data: "+finishChunk+"\n\n"), 0, 0),
			converter, 0, 0, 0,
		)
		output, readErr := drainReader(t, reader)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			t.Fatalf("read err = %v, want a clean EOF", readErr)
		}
		if !reader.SawTerminal() {
			t.Fatal("EOF after finish must release the held terminal")
		}
		if reader.SawErrorEvent() {
			t.Fatal("the release is a completed exchange, not an error")
		}
		if !strings.Contains(output, "response.completed") {
			t.Fatalf("missing success terminal: %q", output)
		}
		if !reportHasFeature(state.report, FeatureMissingStreamSentinel) {
			t.Fatal("the missing-sentinel note is not recorded")
		}
		if got := classifyStreamObservation(streamObservation{
			ReaderErr:         readErr,
			SawErrorEvent:     reader.SawErrorEvent(),
			SawTerminal:       reader.SawTerminal(),
			UpstreamBodyError: reader.UpstreamBodyError(),
		}); got != streamOutcomeSuccess {
			t.Fatalf("classification = %v, want success", got)
		}
	})

	t.Run("reader truncates before any finish", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		converter := newChatToResponsesConverter(state)
		reader := newConvertingReaderWithLimits(
			NewSSEReaderWithLimits(strings.NewReader(
				`data: {"id":"c","object":"chat.completion.chunk","created":1710000000,"model":"gpt-4.1","choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n"), 0, 0),
			converter, 0, 0, 0,
		)
		output, readErr := drainReader(t, reader)
		if readErr == nil || errors.Is(readErr, io.EOF) {
			t.Fatalf("read err = %v, want a truncation error", readErr)
		}
		if !errors.Is(readErr, errStreamTruncated) {
			t.Fatalf("read err = %v, want an errStreamTruncated wrap", readErr)
		}
		if !strings.Contains(readErr.Error(), "before a terminal condition") {
			t.Fatalf("read err = %q, want the before-terminal violation", readErr.Error())
		}
		if reader.SawTerminal() {
			t.Fatal("a stream without any finish_reason must not report success")
		}
		if !reader.SawErrorEvent() {
			t.Fatalf("truncation must emit a client error event: %q", output)
		}
		if got := classifyStreamObservation(streamObservation{
			ReaderErr:         readErr,
			SawErrorEvent:     reader.SawErrorEvent(),
			SawTerminal:       reader.SawTerminal(),
			UpstreamBodyError: reader.UpstreamBodyError(),
		}); got != streamOutcomeUpstreamFailure {
			t.Fatalf("classification = %v, want upstream failure", got)
		}
	})

	t.Run("composed converter finalize without done", func(t *testing.T) {
		chat := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		anthropic := newAnthropicResponsesStreamState(
			testStreamContext(),
			permissiveLossPolicy(),
			ChatCapabilities{},
			"msg_1",
			"gpt-4.1",
			1710000000,
		)
		converter := newChatToAnthropicConverter(chat, anthropic)
		if _, err := converter.Convert(SSEEvent{Data: []byte(finishChunk)}); err != nil {
			t.Fatal(err)
		}
		batch, err := converter.FinalizeEOF()
		if err != nil {
			t.Fatalf("EOF after finish = %v, want a clean release", err)
		}
		if !batch.Terminal {
			t.Fatal("the released batch is not terminal")
		}
		stopped := false
		for _, frame := range batch.Events {
			if frame.Type == "message_stop" {
				stopped = true
			}
		}
		if !stopped {
			t.Fatalf("released frames lack message_stop: %+v", batch.Events)
		}
		if !reportHasFeature(chat.report, FeatureMissingStreamSentinel) {
			t.Fatal("the missing-sentinel note is not recorded")
		}
	})

	t.Run("composed done then finalize", func(t *testing.T) {
		chat := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		anthropic := newAnthropicResponsesStreamState(
			testStreamContext(),
			permissiveLossPolicy(),
			ChatCapabilities{},
			"msg_1",
			"gpt-4.1",
			1710000000,
		)
		converter := newChatToAnthropicConverter(chat, anthropic)
		if _, err := converter.Convert(SSEEvent{Data: []byte(finishChunk)}); err != nil {
			t.Fatal(err)
		}
		batch, err := converter.Convert(SSEEvent{Data: []byte("[DONE]")})
		if err != nil {
			t.Fatal(err)
		}
		if !batch.Terminal {
			t.Fatal("[DONE] batch is not terminal")
		}
		// The subsequent EOF finalize is a clean no-op terminal.
		final, err := converter.FinalizeEOF()
		if err != nil {
			t.Fatalf("finalize after [DONE] = %v, want clean", err)
		}
		if !final.Terminal {
			t.Fatal("finalize after [DONE] must still report terminal")
		}
	})

	t.Run("zero-output finish without done", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		converter := newChatToResponsesConverter(state)
		reader := newConvertingReaderWithLimits(
			NewSSEReaderWithLimits(strings.NewReader(
				"data: "+emptyFinishChunk+"\n\n"), 0, 0),
			converter, 0, 0, 0,
		)
		output, readErr := drainReader(t, reader)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			t.Fatalf("read err = %v, want a clean EOF", readErr)
		}
		if !reader.SawTerminal() {
			t.Fatal("EOF after a zero-output finish must release the held terminal")
		}
		if reader.SawErrorEvent() {
			t.Fatal("the zero-output release is a completed exchange, not an error")
		}
		if !strings.Contains(output, "response.completed") {
			t.Fatalf("missing success terminal: %q", output)
		}
		if !reportHasFeature(state.report, FeatureMissingStreamSentinel) {
			t.Fatal("the missing-sentinel note is not recorded")
		}
	})

	t.Run("zero-output finish with done", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		converter := newChatToResponsesConverter(state)
		reader := newConvertingReaderWithLimits(
			NewSSEReaderWithLimits(strings.NewReader(
				"data: "+emptyFinishChunk+"\n\n"+"data: [DONE]\n\n"), 0, 0),
			converter, 0, 0, 0,
		)
		output, readErr := drainReader(t, reader)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			t.Fatalf("read err = %v", readErr)
		}
		if !reader.SawTerminal() {
			t.Fatal("[DONE] must release the zero-output held terminal")
		}
		if !strings.Contains(output, "response.completed") {
			t.Fatalf("missing success terminal: %q", output)
		}
	})

	t.Run("composed zero-output finish without done", func(t *testing.T) {
		chat := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		anthropic := newAnthropicResponsesStreamState(
			testStreamContext(),
			permissiveLossPolicy(),
			ChatCapabilities{},
			"msg_1",
			"gpt-4.1",
			1710000000,
		)
		converter := newChatToAnthropicConverter(chat, anthropic)
		if _, err := converter.Convert(SSEEvent{Data: []byte(emptyFinishChunk)}); err != nil {
			t.Fatal(err)
		}
		batch, err := converter.FinalizeEOF()
		if err != nil {
			t.Fatalf("EOF after zero-output finish = %v, want a clean release", err)
		}
		if !batch.Terminal {
			t.Fatal("the released zero-output batch is not terminal")
		}
		stopped := false
		for _, frame := range batch.Events {
			if frame.Type == "message_stop" {
				stopped = true
			}
		}
		if !stopped {
			t.Fatalf("released frames lack message_stop: %+v", batch.Events)
		}
		if !reportHasFeature(chat.report, FeatureMissingStreamSentinel) {
			t.Fatal("the missing-sentinel note is not recorded")
		}
	})

	t.Run("composed zero-output finish with done", func(t *testing.T) {
		chat := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		anthropic := newAnthropicResponsesStreamState(
			testStreamContext(),
			permissiveLossPolicy(),
			ChatCapabilities{},
			"msg_1",
			"gpt-4.1",
			1710000000,
		)
		converter := newChatToAnthropicConverter(chat, anthropic)
		if _, err := converter.Convert(SSEEvent{Data: []byte(emptyFinishChunk)}); err != nil {
			t.Fatal(err)
		}
		batch, err := converter.Convert(SSEEvent{Data: []byte("[DONE]")})
		if err != nil {
			t.Fatalf("[DONE] after zero-output finish = %v, want clean release", err)
		}
		if !batch.Terminal {
			t.Fatal("[DONE] batch is not terminal")
		}
	})

	t.Run("done releases cleanly", func(t *testing.T) {
		state := newChatResponsesStreamState(
			testStreamContext(),
			StrictLossPolicy(),
			ChatCapabilities{},
			"resp_1",
			"gpt-4.1",
			1710000000,
			nil,
		)
		converter := newChatToResponsesConverter(state)
		reader := newConvertingReaderWithLimits(
			NewSSEReaderWithLimits(strings.NewReader(
				"data: "+finishChunk+"\n\n"+"data: [DONE]\n\n"), 0, 0),
			converter, 0, 0, 0,
		)
		output, readErr := drainReader(t, reader)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			t.Fatalf("read err = %v", readErr)
		}
		if !reader.SawTerminal() {
			t.Fatal("[DONE] must release the held terminal")
		}
		if !strings.Contains(output, "response.completed") {
			t.Fatalf("missing success terminal: %q", output)
		}
		// A subsequent EOF finalize after the [DONE] release is a clean
		// no-op: the terminal was already emitted.
		if _, err := converter.FinalizeEOF(); err != nil {
			t.Fatalf("finalize after [DONE] = %v, want clean", err)
		}
		if _, err := state.FinalizeEOF(); err != nil {
			t.Fatalf("state finalize after [DONE] = %v, want clean", err)
		}
		// A second release attempt reports no release (idempotence).
		if _, ok := state.releaseTerminal(); ok {
			t.Fatal("releaseTerminal after [DONE] must not release again")
		}
	})
}
