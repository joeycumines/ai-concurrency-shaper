package transcode

import "net/http"

// messagesToResponsesConverter serves a Responses client from an Anthropic
// Messages stream.
type messagesToResponsesConverter struct {
	deliveryGate

	state       *anthropicUpstreamResponsesStreamState
	streamError error
}

func newMessagesToResponsesConverter(state *anthropicUpstreamResponsesStreamState) *messagesToResponsesConverter {
	return &messagesToResponsesConverter{state: state}
}

// Convert processes one upstream frame. The first failure of any kind latches:
// every later call, and FinalizeEOF, propagates it.
func (c *messagesToResponsesConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	return c.call(func() (convertedBatch, error) {
		event, err := decodeAnthropicStreamFrame(frame)
		if err != nil {
			return convertedBatch{}, err
		}
		events, err := c.state.Convert(event)
		if err != nil {
			return convertedBatch{}, err
		}
		batch, err := marshalResponsesEvents(events)
		batch.Terminal = batch.Terminal || c.state.stopped
		return batch, err
	})
}

// FinalizeEOF reports a truncation when the upstream ended before message_stop.
func (c *messagesToResponsesConverter) FinalizeEOF() (convertedBatch, error) {
	return c.call(func() (convertedBatch, error) {
		if c.state.streamError != nil {
			return convertedBatch{}, c.state.streamError
		}
		if !c.state.stopped {
			return convertedBatch{}, upstreamWireError(UpstreamMessages, http.StatusOK, errStreamTruncated)
		}
		return convertedBatch{Terminal: true}, nil
	})
}

func (c *messagesToResponsesConverter) call(convert func() (convertedBatch, error)) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	mark := c.state.beginCall()
	batch, err := convert()
	if err == nil {
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.state.rollbackCall(mark)
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

func (c *messagesToResponsesConverter) ErrorEvent(err error) (frameEvent, bool) {
	return responsesErrorFrame(err, c.nextDeliveredSequence())
}

func (c *messagesToResponsesConverter) ConversionReport() *ConversionReport { return &c.state.report }

func (c *messagesToResponsesConverter) continuityTurns(
	requestTurns []CanonicalTurn, depth int,
) (string, []CanonicalTurn, int, int, bool) {
	if c.streamError != nil {
		return "", nil, 0, 0, false
	}
	return c.state.continuityTurns(requestTurns, depth)
}
