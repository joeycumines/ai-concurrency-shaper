package openairesponses

// EventBuilder allocates sequence numbers. Each event gets exactly one
// sequence number, allocated at construction.
type EventBuilder struct {
	nextSequence int64
}

func (b *EventBuilder) base(eventType string) EventBase {
	base := EventBase{
		Type:           eventType,
		SequenceNumber: b.nextSequence,
	}
	b.nextSequence++
	return base
}

// Created builds a response.created event.
func (b *EventBuilder) Created(response Response) CreatedEvent {
	return CreatedEvent{EventBase: b.base("response.created"), Response: response}
}

// InProgress builds a response.in_progress event.
func (b *EventBuilder) InProgress(response Response) InProgressEvent {
	return InProgressEvent{EventBase: b.base("response.in_progress"), Response: response}
}

// OutputItemAdded builds a response.output_item.added event.
func (b *EventBuilder) OutputItemAdded(outputIndex int64, item OutputItem) OutputItemAddedEvent {
	return OutputItemAddedEvent{
		EventBase:   b.base("response.output_item.added"),
		OutputIndex: outputIndex,
		Item:        item,
	}
}

// OutputItemDone builds a response.output_item.done event.
func (b *EventBuilder) OutputItemDone(outputIndex int64, item OutputItem) OutputItemDoneEvent {
	return OutputItemDoneEvent{
		EventBase:   b.base("response.output_item.done"),
		OutputIndex: outputIndex,
		Item:        item,
	}
}

// ReasoningSummaryPartAdded builds a reasoning summary part added event.
func (b *EventBuilder) ReasoningSummaryPartAdded(
	itemID string, outputIndex int64, summaryIndex int64, part SummaryTextPart,
) ReasoningSummaryPartAddedEvent {
	return ReasoningSummaryPartAddedEvent{
		EventBase:    b.base("response.reasoning_summary_part.added"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		SummaryIndex: summaryIndex,
		Part:         part,
	}
}

// ReasoningSummaryTextDelta builds a reasoning summary text delta event.
func (b *EventBuilder) ReasoningSummaryTextDelta(
	itemID string, outputIndex int64, summaryIndex int64, delta string,
) ReasoningSummaryTextDeltaEvent {
	return ReasoningSummaryTextDeltaEvent{
		EventBase:    b.base("response.reasoning_summary_text.delta"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		SummaryIndex: summaryIndex,
		Delta:        delta,
	}
}

// ReasoningSummaryTextDone builds a reasoning summary text done event.
func (b *EventBuilder) ReasoningSummaryTextDone(
	itemID string, outputIndex int64, summaryIndex int64, text string,
) ReasoningSummaryTextDoneEvent {
	return ReasoningSummaryTextDoneEvent{
		EventBase:    b.base("response.reasoning_summary_text.done"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		SummaryIndex: summaryIndex,
		Text:         text,
	}
}

// ReasoningSummaryPartDone builds a reasoning summary part done event.
func (b *EventBuilder) ReasoningSummaryPartDone(
	itemID string, outputIndex int64, summaryIndex int64, part SummaryTextPart,
) ReasoningSummaryPartDoneEvent {
	return ReasoningSummaryPartDoneEvent{
		EventBase:    b.base("response.reasoning_summary_part.done"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		SummaryIndex: summaryIndex,
		Part:         part,
	}
}

// ContentPartAdded builds a response.content_part.added event.
func (b *EventBuilder) ContentPartAdded(
	itemID string, outputIndex int64, contentIndex int64, part StreamContentPart,
) ContentPartAddedEvent {
	return ContentPartAddedEvent{
		EventBase:    b.base("response.content_part.added"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		ContentIndex: contentIndex,
		Part:         part,
	}
}

// TextDelta builds a response.output_text.delta event with an empty non-nil
// logprobs array, as required by the wire contract.
func (b *EventBuilder) TextDelta(
	itemID string, outputIndex int64, contentIndex int64, delta string,
) TextDeltaEvent {
	return TextDeltaEvent{
		EventBase:    b.base("response.output_text.delta"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		ContentIndex: contentIndex,
		Delta:        delta,
		Logprobs:     make([]TextLogprob, 0),
	}
}

// TextDone builds a response.output_text.done event with an empty non-nil
// logprobs array.
func (b *EventBuilder) TextDone(
	itemID string, outputIndex int64, contentIndex int64, text string,
) TextDoneEvent {
	return TextDoneEvent{
		EventBase:    b.base("response.output_text.done"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		ContentIndex: contentIndex,
		Text:         text,
		Logprobs:     make([]TextLogprob, 0),
	}
}

// ContentPartDone builds a response.content_part.done event.
func (b *EventBuilder) ContentPartDone(
	itemID string, outputIndex int64, contentIndex int64, part StreamContentPart,
) ContentPartDoneEvent {
	return ContentPartDoneEvent{
		EventBase:    b.base("response.content_part.done"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		ContentIndex: contentIndex,
		Part:         part,
	}
}

// FunctionArgumentsDelta builds a response.function_call_arguments.delta
// event. The partial payload is carried by delta.
func (b *EventBuilder) FunctionArgumentsDelta(
	itemID string, outputIndex int64, delta string,
) FunctionCallArgumentsDeltaEvent {
	return FunctionCallArgumentsDeltaEvent{
		EventBase:   b.base("response.function_call_arguments.delta"),
		ItemID:      itemID,
		OutputIndex: outputIndex,
		Delta:       delta,
	}
}

// FunctionArgumentsDone builds a response.function_call_arguments.done event
// carrying the finalized arguments (never a partial payload). The official
// event has no name field: call identity comes from the item-added
// lifecycle.
func (b *EventBuilder) FunctionArgumentsDone(
	itemID string, outputIndex int64, arguments string,
) FunctionCallArgumentsDoneEvent {
	return FunctionCallArgumentsDoneEvent{
		EventBase:   b.base("response.function_call_arguments.done"),
		ItemID:      itemID,
		OutputIndex: outputIndex,
		Arguments:   arguments,
	}
}

// RefusalDelta builds a response.refusal.delta event.
func (b *EventBuilder) RefusalDelta(
	itemID string, outputIndex int64, contentIndex int64, delta string,
) RefusalDeltaEvent {
	return RefusalDeltaEvent{
		EventBase:    b.base("response.refusal.delta"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		ContentIndex: contentIndex,
		Delta:        delta,
	}
}

// RefusalDone builds a response.refusal.done event.
func (b *EventBuilder) RefusalDone(
	itemID string, outputIndex int64, contentIndex int64, refusal string,
) RefusalDoneEvent {
	return RefusalDoneEvent{
		EventBase:    b.base("response.refusal.done"),
		ItemID:       itemID,
		OutputIndex:  outputIndex,
		ContentIndex: contentIndex,
		Refusal:      refusal,
	}
}

// Completed builds a response.completed event.
func (b *EventBuilder) Completed(response Response) CompletedEvent {
	return CompletedEvent{EventBase: b.base("response.completed"), Response: response}
}

// Incomplete builds a response.incomplete event.
func (b *EventBuilder) Incomplete(response Response) IncompleteEvent {
	return IncompleteEvent{EventBase: b.base("response.incomplete"), Response: response}
}

// Failed builds a response.failed event.
func (b *EventBuilder) Failed(response Response) FailedEvent {
	return FailedEvent{EventBase: b.base("response.failed"), Response: response}
}

// Error builds an error event.
func (b *EventBuilder) Error(code string, message string, param string) ErrorEvent {
	return ErrorEvent{
		EventBase: b.base("error"),
		Code:      code,
		Message:   message,
		Param:     param,
	}
}
