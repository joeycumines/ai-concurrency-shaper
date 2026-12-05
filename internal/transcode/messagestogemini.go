package transcode

import (
	"errors"
	"net/http"
)

// messagesToGeminiConverter composes the Anthropic-to-Responses state with the
// Gemini client state in memory, like the other composed converters.
type messagesToGeminiConverter struct {
	deliveryGate

	upstream *anthropicUpstreamResponsesStreamState
	gemini   *geminiStreamClientState

	// streamError latches the converter's own failure — a frame it could not
	// decode or convert — so a caller that ignores the returned error cannot
	// still obtain a clean terminal from a later frame or EOF.
	streamError error
}

func newMessagesToGeminiConverter(
	upstream *anthropicUpstreamResponsesStreamState,
	gemini *geminiStreamClientState,
) *messagesToGeminiConverter {
	return &messagesToGeminiConverter{upstream: upstream, gemini: gemini}
}

// Convert processes one upstream Anthropic SSE frame. The first failure of
// any kind latches: every later call, and FinalizeEOF, propagates it.
func (c *messagesToGeminiConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	upstreamMark, geminiMark := c.upstream.beginCall(), c.gemini.beginCall()
	batch, err := c.convertFrame(frame)
	if err == nil {
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.upstream.rollbackCall(upstreamMark)
		c.gemini.rollbackCall(geminiMark)
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

// convertFrame converts one frame, leaving failure latching to Convert.
func (c *messagesToGeminiConverter) convertFrame(frame SSEEvent) (convertedBatch, error) {
	if c.upstream.streamError != nil {
		return convertedBatch{}, c.upstream.streamError
	}
	if c.gemini.streamError != nil {
		return convertedBatch{}, c.gemini.streamError
	}
	event, err := decodeAnthropicStreamFrame(frame)
	if err != nil {
		return convertedBatch{}, err
	}
	events, err := c.upstream.Convert(event)
	if err != nil {
		return convertedBatch{}, err
	}
	batch, err := convertGeminiEvents(c.gemini, events)
	if err != nil && c.upstream.streamError != nil {
		// An upstream error event latched the upstream state and was
		// re-rendered by the Gemini state as its own failure: the upstream
		// instance is the root failure, so Convert and FinalizeEOF report the
		// same one.
		return convertedBatch{}, c.upstream.streamError
	}
	return batch, err
}

// FinalizeEOF reports a truncation when the upstream ended before message_stop.
func (c *messagesToGeminiConverter) FinalizeEOF() (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	upstreamMark, geminiMark := c.upstream.beginCall(), c.gemini.beginCall()
	batch, err := c.finalizeEOF()
	if err == nil {
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.upstream.rollbackCall(upstreamMark)
		c.gemini.rollbackCall(geminiMark)
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

// finalizeEOF reports a truncation unless both message_stop and the Gemini
// terminal it produces were committed, leaving failure latching to
// FinalizeEOF.
func (c *messagesToGeminiConverter) finalizeEOF() (convertedBatch, error) {
	if c.upstream.streamError != nil {
		return convertedBatch{}, c.upstream.streamError
	}
	if c.gemini.streamError != nil {
		return convertedBatch{}, c.gemini.streamError
	}
	if !c.upstream.stopped {
		return convertedBatch{}, upstreamWireError(
			UpstreamMessages, http.StatusOK, errStreamTruncated,
		)
	}
	// message_stop commits a terminal on the Gemini client; a stop without a
	// committed terminal is not a clean end of the stream.
	if !c.gemini.sawTerminal {
		return convertedBatch{}, upstreamWireError(
			UpstreamMessages,
			http.StatusOK,
			errors.New("messages stream stopped without a committed terminal"),
		)
	}
	return convertedBatch{Terminal: true}, nil
}

// ErrorEvent renders a failure as the Gemini data-only error frame.
func (c *messagesToGeminiConverter) ErrorEvent(err error) (frameEvent, bool) {
	return c.gemini.streamErrorFrame(err)
}

// ConversionReport returns the losses and notes of both states.
func (c *messagesToGeminiConverter) ConversionReport() *ConversionReport {
	return mergeConversionReports(&c.upstream.report, &c.gemini.report)
}

// convertGeminiEvents feeds Responses events to the Gemini state and marshals
// the chunks it produces into one batch.
func convertGeminiEvents(gemini *geminiStreamClientState, events []ResponsesSSEEvent) (convertedBatch, error) {
	var chunks []geminiResponse
	for _, event := range events {
		converted, err := gemini.Convert(event)
		if err != nil {
			return convertedBatch{}, err
		}
		chunks = append(chunks, converted...)
	}
	batch, err := gemini.encodeChunks(chunks)
	if err != nil {
		return convertedBatch{}, err
	}
	batch.Terminal = gemini.sawTerminal
	return batch, nil
}

func (c *messagesToGeminiConverter) continuityTurns(requestTurns []CanonicalTurn, depth int) (string, []CanonicalTurn, int, int, bool) {
	if c.streamError != nil {
		return "", nil, 0, 0, false
	}
	return c.gemini.continuityTurns(requestTurns, depth)
}
