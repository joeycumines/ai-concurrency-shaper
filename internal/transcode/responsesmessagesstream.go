package transcode

import "net/http"

// messagesToResponsesConverter translates an Anthropic Messages SSE stream
// directly into OpenAI Responses SSE frames for ClientResponses -> UpstreamMessages.
type messagesToResponsesConverter struct {
	deliveryGate

	upstream    *anthropicUpstreamResponsesStreamState
	streamError error
}

func newMessagesToResponsesConverter(upstream *anthropicUpstreamResponsesStreamState) *messagesToResponsesConverter {
	return &messagesToResponsesConverter{upstream: upstream}
}

func (c *messagesToResponsesConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	mark := c.upstream.beginCall()
	batch, err := c.convertFrame(frame)
	if err == nil {
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.upstream.rollbackCall(mark)
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

func (c *messagesToResponsesConverter) convertFrame(frame SSEEvent) (convertedBatch, error) {
	if c.upstream.streamError != nil {
		return convertedBatch{}, c.upstream.streamError
	}
	event, err := decodeAnthropicStreamFrame(frame)
	if err != nil {
		return convertedBatch{}, err
	}
	events, err := c.upstream.Convert(event)
	if err != nil {
		return convertedBatch{}, err
	}
	return marshalResponsesEvents(events)
}

func (c *messagesToResponsesConverter) FinalizeEOF() (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	if c.upstream.streamError != nil {
		c.streamError = c.upstream.streamError
		return convertedBatch{}, c.streamError
	}
	if !c.upstream.stopped {
		c.streamError = upstreamWireError(UpstreamMessages, http.StatusOK, errStreamTruncated)
		return convertedBatch{}, c.streamError
	}
	batch, err := c.gate(convertedBatch{Terminal: true})
	if err != nil {
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

func (c *messagesToResponsesConverter) ErrorEvent(err error) (frameEvent, bool) {
	return responsesErrorFrame(err, c.nextDeliveredSequence())
}

func (c *messagesToResponsesConverter) ConversionReport() *ConversionReport {
	return &c.upstream.report
}
