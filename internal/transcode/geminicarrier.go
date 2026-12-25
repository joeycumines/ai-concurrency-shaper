package transcode

import (
	"fmt"
	"slices"
	"unicode/utf8"
)

// geminiCarrierPosition locates an opaque record relative to the client-visible
// text and calls in a model content. Text offsets are independent of streaming
// fragmentation. Both coordinates are authenticated inside the carrier.
type geminiCarrierPosition struct {
	TextBytes int
	Calls     int
}

// The tokens used within one response conversion are temporary references to
// replay units. They never enter a client document or reference store; Gemini
// sealing occurs once the final bundle and its placement are known.
func (c *ExchangeContext) deferGeminiUnits(units []ReplayUnit) (string, bool) {
	if len(units) > EnvelopeMaxRecordsPerEnvelope {
		return "", false
	}
	limit := c.ReasoningCodec.MaxArtifactBytes
	if limit <= 0 {
		limit = DefaultMaxEnvelopeArtifactBytes
	}
	size := 0
	for _, unit := range units {
		if _, err := unit.record(); err != nil {
			return "", false
		}
		for _, field := range unit.Fields {
			size += len(field)
		}
	}
	if size > limit {
		c.observeEnvelope(EnvelopeEvent{Op: EnvelopeOpSeal, Outcome: EnvelopeOutcomeMiss, Reason: ReasoningEnvelopeMissSizeLimit, Bytes: size})
		return "", false
	}
	if c.deferredGeminiCarriers == nil {
		c.deferredGeminiCarriers = make(map[string][]ReplayUnit)
	}
	token := c.IDs.New("gemini_carrier_")
	c.deferredGeminiCarriers[token] = units
	return token, true
}

func (c *ExchangeContext) hasDeferredGeminiCarrier(token string) bool {
	return c != nil && c.deferredGeminiCarriers[token] != nil
}

// geminiCarrierBatch removes intermediate carrier parts while remembering the
// exact cursor at each record. Only the final client chunk emits the bundle.
type geminiCarrierBatch struct {
	position geminiCarrierPosition
	units    []ReplayUnit
}

func (b *geminiCarrierBatch) collect(parts []geminiPart, c *ExchangeContext) []geminiPart {
	visible := parts[:0]
	for _, part := range parts {
		if part.ThoughtSignature != nil && c.hasDeferredGeminiCarrier(*part.ThoughtSignature) {
			units := c.deferredGeminiCarriers[*part.ThoughtSignature]
			for _, unit := range units {
				unit.Anchor.GeminiTextBytes = new(b.position.TextBytes)
				unit.Anchor.GeminiCalls = new(b.position.Calls)
				b.units = append(b.units, unit)
			}
			delete(c.deferredGeminiCarriers, *part.ThoughtSignature)
			continue
		}
		visible = append(visible, part)
		if part.FunctionCall != nil {
			b.position.Calls++
		}
		if part.Text != nil && (part.Thought == nil || !*part.Thought) {
			b.position.TextBytes += len(*part.Text)
		}
	}
	return visible
}

func (b *geminiCarrierBatch) finish(c *ExchangeContext, report *ConversionReport) ([]geminiPart, error) {
	// Do not defer the final sealing operation.
	if len(b.units) == 0 {
		return nil, nil
	}
	c.deferGeminiCarriers = false
	defer func() { c.deferGeminiCarriers = true }()
	limit := c.ReasoningCodec.MaxArtifactBytes
	if limit <= 0 {
		limit = DefaultMaxEnvelopeArtifactBytes
	}
	var parts []geminiPart
	for len(b.units) > 0 {
		count, size := 0, 0
		for count < len(b.units) && count < EnvelopeMaxRecordsPerEnvelope {
			unitSize := 0
			for _, field := range b.units[count].Fields {
				unitSize += len(field)
			}
			if count > 0 && size+unitSize > limit {
				break
			}
			size += unitSize
			count++
		}
		token, ok := c.sealReasoningUnits(nil, b.units[:count]...)
		b.units = b.units[count:]
		if !ok {
			if err := report.Lose(c.lossPolicy(), FeatureAuthenticatedThinking, "candidates[].content.parts", "the provider's reasoning bundle cannot be carried for this client"); err != nil {
				return nil, err
			}
			continue
		}
		parts = append(parts, geminiEnvelopePart(token))
	}
	return parts, nil
}

// appendContentTurns adds the turns of one content. A chat session of Google's
// SDKs keeps every streamed chunk as a model content of its own, so the chunk
// that ended a reply returns as a content of carriers, of an empty text, or of
// both. Its carriers are positioned in the whole reply: the model contents
// before it, back to the previous carrier, become the one turn they were.
func (d *geminiDecoder) appendContentTurns(turns, added []CanonicalTurn, path string) ([]CanonicalTurn, error) {
	first := len(turns)
	if first == 0 || turns[first-1].Role != CanonicalAssistant ||
		len(added) != 1 || added[0].Role != CanonicalAssistant {
		return append(turns, added...), nil
	}
	var carriers []CanonicalPart
	for _, part := range added[0].Parts {
		switch value := part.(type) {
		case CanonicalReasoning:
			carriers = append(carriers, value)
			continue
		case CanonicalText:
			if value.Text == "" {
				continue
			}
		}
		return append(turns, added...), nil
	}
	if len(carriers) < len(added[0].Parts) {
		if err := d.report.Note(FeatureGeminiEmptyContent, path+".parts",
			"the empty text that ended a streamed reply is not replayed"); err != nil {
			return nil, err
		}
	}
	if len(carriers) == 0 {
		return turns, nil
	}
	carries := func(turn CanonicalTurn) bool {
		return slices.ContainsFunc(turn.Parts, func(part CanonicalPart) bool {
			_, ok := part.(CanonicalReasoning)
			return ok
		})
	}
	reply := CanonicalTurn{Role: CanonicalAssistant}
	for first > 0 && turns[first-1].Role == CanonicalAssistant && !carries(turns[first-1]) {
		first--
	}
	for _, turn := range turns[first:] {
		reply.Parts = append(reply.Parts, turn.Parts...)
	}
	reply.Parts = append(reply.Parts, carriers...)
	return append(turns[:first], reply), nil
}

// restoreGeminiCarrierPositions interleaves the authenticated records with
// their text/call boundary. It never attaches a record to a different turn,
// splits UTF-8 mid-codepoint, invents visible content, or reorders other data.
func restoreGeminiCarrierPositions(parts []CanonicalPart, policy LossPolicy, report *ConversionReport, path string) ([]CanonicalPart, error) {
	var anchored []CanonicalReasoning
	var visible []CanonicalPart
	for _, part := range parts {
		if record, ok := part.(CanonicalReasoning); ok && record.GeminiPosition != nil {
			anchored = append(anchored, record)
			continue
		}
		visible = append(visible, part)
	}
	if len(anchored) == 0 {
		return parts, nil
	}
	var out []CanonicalPart
	position := geminiCarrierPosition{}
	insert := func() {
		for len(anchored) > 0 && *anchored[0].GeminiPosition == position {
			record := anchored[0]
			record.GeminiPosition = nil
			out = append(out, record)
			anchored = anchored[1:]
		}
	}
	for _, part := range visible {
		insert()
		switch value := part.(type) {
		case CanonicalText:
			text := value.Text
			for len(anchored) > 0 {
				target := anchored[0].GeminiPosition
				offset := target.TextBytes - position.TextBytes
				if target.Calls != position.Calls || offset <= 0 || offset >= len(text) || !utf8.RuneStart(text[offset]) {
					break
				}
				out = append(out, CanonicalText{Text: text[:offset]})
				text = text[offset:]
				position.TextBytes += offset
				insert()
			}
			position.TextBytes += len(text)
			out = append(out, CanonicalText{Text: text})
		case CanonicalFunctionCall:
			position.Calls++
			out = append(out, part)
		default:
			out = append(out, part)
		}
	}
	insert()
	if len(anchored) > 0 {
		first := *anchored[0].GeminiPosition
		if err := report.loseWithCause(policy, FeatureAuthenticatedThinking, path, fmt.Sprintf(
			"%d replay records no longer match their Gemini model content positions (first wants text=%d calls=%d, content ends at text=%d calls=%d)",
			len(anchored), first.TextBytes, first.Calls, position.TextBytes, position.Calls), "anchor_mismatch"); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// pairResponsesReasoning uses the complete terminal output rather than an
// early reasoning item.done event, when following item ids are not yet known.
func (b *geminiCarrierBatch) pairResponsesReasoning(output []ResponsesOutputItem) {
	byID := make(map[string][]pairedItemID)
	for i, item := range output {
		reasoning, ok := item.(*ResponsesReasoningOutputItem)
		if !ok {
			continue
		}
		for _, sibling := range output[i+1:] {
			if _, again := sibling.(*ResponsesReasoningOutputItem); again {
				break
			}
			id := responsesOutputItemID(sibling)
			if id == "" {
				break
			}
			byID[reasoning.ID] = append(byID[reasoning.ID], pairedItemID{Type: itemTypeName(sibling), ID: id})
		}
	}
	for i := range b.units {
		unit := &b.units[i]
		if unit.Kind == ReplayResponsesReasoning {
			unit.Anchor.setPairedItems(byID[unit.Anchor.ItemID])
		}
	}
}
