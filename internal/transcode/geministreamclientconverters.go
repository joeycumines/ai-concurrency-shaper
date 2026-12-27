package transcode

import (
	"errors"
	"fmt"
	"net/http"
)

// chatToGeminiConverter composes the Chat-to-Responses state with the
// Responses-to-Gemini state strictly in memory, like chatToAnthropicConverter.
type chatToGeminiConverter struct {
	deliveryGate

	chat   *chatResponsesStreamState
	gemini *geminiStreamClientState

	// streamError latches the converter's own failure — a frame it could not
	// decode or convert — so a caller that ignores the returned error cannot
	// still obtain a clean terminal from [DONE] or EOF.
	streamError error
}

func newChatToGeminiConverter(
	chat *chatResponsesStreamState,
	gemini *geminiStreamClientState,
) *chatToGeminiConverter {
	return &chatToGeminiConverter{chat: chat, gemini: gemini}
}

// Convert processes one upstream Chat SSE frame through both state machines.
// The first failure of any kind latches: every later call, and FinalizeEOF,
// propagates it.
func (c *chatToGeminiConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	chatMark, geminiMark := c.chat.beginCall(), c.gemini.beginCall()
	batch, err := c.convertFrame(frame)
	if err == nil {
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.chat.rollbackCall(chatMark)
		c.gemini.rollbackCall(geminiMark)
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

// convertFrame converts one frame, leaving failure latching to Convert.
func (c *chatToGeminiConverter) convertFrame(frame SSEEvent) (convertedBatch, error) {
	if c.chat.streamError != nil {
		return convertedBatch{}, c.chat.streamError
	}
	if c.gemini.streamError != nil {
		return convertedBatch{}, c.gemini.streamError
	}
	chunk, err := chatStreamChunkFromSSE(frame)
	if errors.Is(err, errChatStreamDone) {
		if !c.chat.sawFinish {
			return convertedBatch{}, errChatDoneBeforeTerminal()
		}
		batch, releaseErr := c.releaseTerminals()
		if releaseErr != nil {
			return convertedBatch{}, releaseErr
		}
		if batch.Terminal || len(batch.Events) > 0 {
			return batch, nil
		}
		return convertedBatch{}, errChatDoneBeforeTerminal()
	}
	if err != nil {
		return convertedBatch{}, err
	}
	responsesEvents, err := c.chat.Convert(chunk)
	if err != nil {
		return convertedBatch{}, err
	}
	return c.convertResponsesEvents(responsesEvents)
}

func (c *chatToGeminiConverter) convertResponsesEvents(events []ResponsesSSEEvent) (convertedBatch, error) {
	var chunks []geminiResponse
	for _, event := range events {
		converted, err := c.gemini.Convert(event)
		if err != nil {
			return convertedBatch{}, err
		}
		chunks = append(chunks, converted...)
	}
	batch, err := c.gemini.encodeChunks(chunks)
	if err != nil {
		return convertedBatch{}, err
	}
	batch.Terminal = c.gemini.sawTerminal
	return batch, nil
}

func (c *chatToGeminiConverter) releaseTerminals() (convertedBatch, error) {
	var batch convertedBatch
	if held, ok := c.chat.releaseTerminal(); ok {
		converted, err := c.convertResponsesEvents(held)
		if err != nil {
			return convertedBatch{}, err
		}
		batch.Events = append(batch.Events, converted.Events...)
		batch.Terminal = converted.Terminal
	}
	return batch, nil
}

// FinalizeEOF releases the held Chat terminal when the upstream ended after a
// finishing chunk without the [DONE] sentinel. A stream that ends without any
// finish reason is a truncation, never a released terminal.
func (c *chatToGeminiConverter) FinalizeEOF() (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	chatMark, geminiMark := c.chat.beginCall(), c.gemini.beginCall()
	batch, err := c.finalizeEOF()
	if err == nil {
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.chat.rollbackCall(chatMark)
		c.gemini.rollbackCall(geminiMark)
		c.streamError = err
		return convertedBatch{}, err
	}
	return batch, nil
}

// finalizeEOF releases the Chat held terminal at EOF, leaving failure latching
// to FinalizeEOF.
func (c *chatToGeminiConverter) finalizeEOF() (convertedBatch, error) {
	// Both states' latches are checked: a failure fed to a state directly must
	// not be washed out at EOF.
	if c.chat.streamError != nil {
		return convertedBatch{}, c.chat.streamError
	}
	if c.gemini.streamError != nil {
		return convertedBatch{}, c.gemini.streamError
	}
	if c.chat.sawFinish && !c.chat.terminalReleased {
		batch, err := c.releaseTerminals()
		if err != nil {
			return convertedBatch{}, err
		}
		// The note follows the release, so it describes a completion that was
		// actually released on EOF.
		if err := c.chat.noteMissingSentinel(); err != nil {
			return convertedBatch{}, err
		}
		batch.Terminal = true
		return batch, nil
	}
	// The terminal is reportable only when the Gemini state actually
	// committed it: a release that failed left the Chat flags set but never
	// produced the client's terminal chunk.
	if c.gemini.sawTerminal {
		return convertedBatch{Terminal: true}, nil
	}
	return convertedBatch{}, upstreamWireError(
		UpstreamChatCompletions, http.StatusOK, errStreamTruncated,
	)
}

// ErrorEvent renders a stream failure as the Gemini error frame.
func (c *chatToGeminiConverter) ErrorEvent(err error) (frameEvent, bool) {
	return c.gemini.streamErrorFrame(err)
}

// ConversionReport merges the losses of both states: one entry per feature at
// path, a loss record winning over a note for the same key, dropped counts
// summed.
func (c *chatToGeminiConverter) ConversionReport() *ConversionReport {
	return mergeConversionReports(&c.chat.report, &c.gemini.report)
}

// responsesToGeminiConverter decodes upstream Responses SSE and feeds the typed
// events to the Gemini state, like responsesToAnthropicConverter.
type responsesToGeminiConverter struct {
	deliveryGate

	state *geminiStreamClientState

	// missingEventNameNoted gates the missing-event-name note to once per
	// stream.
	missingEventNameNoted bool

	// streamError latches the converter's own failure — a frame it could not
	// decode, validate, or convert — so a caller that ignores the returned
	// error cannot still obtain a clean terminal from [DONE] or EOF.
	streamError error
}

func newResponsesToGeminiConverter(state *geminiStreamClientState) *responsesToGeminiConverter {
	return &responsesToGeminiConverter{state: state}
}

// Convert processes one upstream Responses SSE frame. The first failure of
// any kind latches: every later call, and FinalizeEOF, propagates it.
func (c *responsesToGeminiConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	mark := c.state.beginCall()
	batch, err := c.convertFrame(frame)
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

// convertFrame converts one frame, leaving failure latching to Convert.
func (c *responsesToGeminiConverter) convertFrame(frame SSEEvent) (convertedBatch, error) {
	if c.state.streamError != nil {
		return convertedBatch{}, c.state.streamError
	}
	data := trimJSONSpace(frame.Data)
	if isResponsesDoneSentinel(data) {
		if c.state.sawTerminal {
			return convertedBatch{Terminal: true}, nil
		}
		// Deliberately not errStreamTruncated: a [DONE] before a terminal is
		// a sentinel protocol violation (upstream-wire class), not an EOF
		// truncation marked at the truncation sites.
		return convertedBatch{}, upstreamWireError(
			UpstreamResponses,
			http.StatusOK,
			errors.New("responses stream [DONE] before a terminal condition"),
		)
	}
	event, err := decodeResponsesSSEEvent(data)
	if err != nil {
		return convertedBatch{}, err
	}
	if frame.Event != "" {
		if err := validateEventNameMatchesJSONType(frame); err != nil {
			return convertedBatch{}, upstreamWireError(UpstreamResponses, http.StatusOK, err)
		}
	}
	c.state.pairedItemIDs = frame.PairedItemIDs
	chunks, err := c.state.Convert(event)
	c.state.pairedItemIDs = nil
	if err != nil {
		return convertedBatch{}, err
	}
	// The note is recorded only for a frame the state actually converted: it
	// describes routing that produced client output, and a refused frame
	// leaves the note behind on a failed exchange otherwise.
	if frame.Event == "" {
		if !c.missingEventNameNoted {
			c.missingEventNameNoted = true
			if err := c.state.report.Note(
				FeatureMissingEventName,
				"responses[].stream",
				"the upstream stream omitted the SSE event: name; the event was routed by its JSON type",
			); err != nil {
				return convertedBatch{}, err
			}
		}
	}
	batch, err := c.state.encodeChunks(chunks)
	if err != nil {
		return convertedBatch{}, err
	}
	batch.Terminal = c.state.sawTerminal
	return batch, nil
}

// FinalizeEOF reports a truncation when the upstream ended before a terminal
// condition; a stream that reached its terminal has nothing left to release.
func (c *responsesToGeminiConverter) FinalizeEOF() (convertedBatch, error) {
	// Both latches are checked: the converter's own (a frame it failed on)
	// and the state's (a failure fed to the state directly). Either way, a
	// failed stream can never report a clean terminal at EOF.
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	if c.state.streamError != nil {
		return convertedBatch{}, c.state.streamError
	}
	mark := c.state.beginCall()
	batch, err := c.finalizeEOF()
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

// finalizeEOF reports the truncation when no terminal was committed, leaving
// failure latching to FinalizeEOF.
func (c *responsesToGeminiConverter) finalizeEOF() (convertedBatch, error) {
	if !c.state.sawTerminal {
		return convertedBatch{}, upstreamWireError(
			UpstreamResponses, http.StatusOK, errStreamTruncated,
		)
	}
	return convertedBatch{Terminal: true}, nil
}

// ErrorEvent renders a stream failure as the Gemini error frame.
func (c *responsesToGeminiConverter) ErrorEvent(err error) (frameEvent, bool) {
	return c.state.streamErrorFrame(err)
}

// ConversionReport returns the losses of the Gemini state.
func (c *responsesToGeminiConverter) ConversionReport() *ConversionReport {
	return &c.state.report
}

// mergeConversionReports combines two state reports. Entries are kept once per
// feature and path, in order, and the dropped counts are summed so a saturated
// report stays visible. When the same feature at the SAME path was recorded on
// both sides of a composed converter, the two entries describe one occurrence's
// fate on the wire and the upstream side: a loss record is the more severe,
// truthful outcome (the feature was dropped), so it wins over a note (a
// sanctioned encoding) claiming the feature was mapped. Without this, a
// chat→Gemini stream could report the same provider reasoning both as mapped
// to native thinking blocks and as dropped. Entries for the same feature at
// DIFFERENT paths are distinct occurrences and are all kept.
func mergeConversionReports(a, b *ConversionReport) *ConversionReport {
	merged := ConversionReport{Dropped: a.Dropped + b.Dropped}
	seen := make(map[string]ConversionLoss, len(a.Losses)+len(b.Losses))
	order := make([]string, 0, len(a.Losses)+len(b.Losses))
	for _, losses := range [][]ConversionLoss{a.Losses, b.Losses} {
		for _, loss := range losses {
			key := fmt.Sprintf("%s at %s", loss.Feature, loss.Path)
			if existing, ok := seen[key]; ok {
				// Same feature at the same path: the loss record is the
				// more severe truthful outcome and wins over a note.
				if existing.Kind != LossRecord && loss.Kind == LossRecord {
					seen[key] = loss
				}
				continue
			}
			seen[key] = loss
			order = append(order, key)
		}
	}
	for _, key := range order {
		merged.Losses = append(merged.Losses, seen[key])
	}
	return &merged
}

func (c *chatToGeminiConverter) continuityTurns(requestTurns []CanonicalTurn, depth int) (string, []CanonicalTurn, int, int, bool) {
	if c.streamError != nil {
		return "", nil, 0, 0, false
	}
	return c.gemini.continuityTurns(requestTurns, depth)
}

func (c *responsesToGeminiConverter) continuityTurns(requestTurns []CanonicalTurn, depth int) (string, []CanonicalTurn, int, int, bool) {
	return c.state.continuityTurns(requestTurns, depth)
}
