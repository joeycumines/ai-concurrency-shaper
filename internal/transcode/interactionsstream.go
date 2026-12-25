package transcode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminiinteractions"
)

func interactionsTime() string { return time.Now().UTC().Format(time.RFC3339) }

// interactionsUpstreamState converts Interactions stream events into typed
// Responses events. Text and thoughts stream as they arrive; a call is emitted
// when its step stops, because its arguments are complete only then.
type interactionsUpstreamState struct {
	// items emits the output items, as it does for a Gemini upstream.
	items *geminiResponsesStreamState

	id    string // pinned by interaction.created
	ended bool
	open  *interactionsOpenStep
	next  int                       // index of the next step
	steps []geminiinteractions.Step // completed output, before client rendering
	// providerSteps are the provider's own steps already decided, in order: the
	// JSON of a sealed one, nil for a lost one.
	providerSteps []json.RawMessage

	checkpointStatus string
	checkpointUsage  *geminiinteractions.Usage
}

type interactionsOpenStep struct {
	step      geminiinteractions.Step
	arguments strings.Builder
	text      strings.Builder
	// signatureReplaced is set once a delta has replaced the signature the step opened
	// with.
	signatureReplaced bool
	// partial is set once a provider step had a delta, whose members only the
	// provider knows: the step it opened with is then not the whole step.
	partial bool
}

func newInteractionsUpstreamState(items *geminiResponsesStreamState) *interactionsUpstreamState {
	items.upstream = UpstreamInteractions
	return &interactionsUpstreamState{items: items}
}

func (s *interactionsUpstreamState) convert(e geminiinteractions.Event) ([]ResponsesSSEEvent, error) {
	if s.ended {
		return nil, interactionsWireError(errors.New("an interaction event arrived after the terminal"))
	}
	if err := s.items.budget.addEvent(); err != nil {
		return nil, interactionsWireError(err)
	}
	if e.EventType == "error" {
		message := "the upstream sent an error event"
		if e.Error != nil && e.Error.Message != "" {
			message = e.Error.Message
		}
		return nil, upstreamStreamFailure(message)
	}
	if s.id == "" && e.EventType != "interaction.created" {
		return nil, interactionsWireError(fmt.Errorf("a %s event before interaction.created", e.EventType))
	}
	switch e.EventType {
	case "interaction.created":
		if s.id != "" {
			return nil, interactionsWireError(errors.New("interaction.created repeated"))
		}
		s.id = e.Interaction.ID
		return s.items.startEvents(), nil
	case "interaction.status_update":
		return nil, s.checkpoint(e)
	case "step.start":
		if s.open != nil || *e.Index != s.next {
			return nil, interactionsWireError(fmt.Errorf("step %d started out of order", *e.Index))
		}
		s.checkpointUsage = nil // later output makes an earlier usage checkpoint partial
		s.open = &interactionsOpenStep{step: *e.Step}
		return s.start()
	case "step.delta", "step.stop":
		if s.open == nil || *e.Index != s.next {
			return nil, interactionsWireError(fmt.Errorf("a %s addresses step %d, which is not open", e.EventType, *e.Index))
		}
		if e.EventType == "step.delta" {
			s.checkpointUsage = nil
			return s.delta(*e.Delta)
		}
		events, err := s.stop()
		s.open = nil
		s.next++
		return events, err
	}
	return s.complete(*e.Interaction)
}

// start emits what a step already carries when it opens.
func (s *interactionsUpstreamState) start() ([]ResponsesSSEEvent, error) {
	step := s.open.step
	switch step.Type {
	case "model_output":
		if message, failed := step.Failure(); failed {
			return nil, upstreamStreamFailure(message)
		}
		return s.contents(step.Content)
	case "thought":
		if err := s.items.chargeTotal(len(step.Signature), "thought signature"); err != nil {
			return nil, err
		}
		s.open.step.Summary = nil
		var events []ResponsesSSEEvent
		for _, content := range step.Summary {
			converted, err := s.thought(content)
			if err != nil {
				return nil, err
			}
			events = append(events, converted...)
		}
		return events, nil
	case "function_call":
		if err := s.items.checkDeltaBounds(len(step.Arguments), "tool arguments"); err != nil {
			return nil, err
		}
		return nil, s.items.chargeTotal(len(step.Arguments), "tool arguments")
	}
	// A stored interaction repeats its input, and a provider step is decided
	// when it stops.
	return nil, nil
}

func (s *interactionsUpstreamState) loseProviderStep(index int) error {
	return s.items.report.Lose(s.items.policy, FeatureGeminiProviderTools, fmt.Sprintf("steps[%d]", index),
		"a step of a provider-executed tool cannot be reproduced for this client")
}

func (s *interactionsUpstreamState) contents(contents []geminiinteractions.Content) ([]ResponsesSSEEvent, error) {
	text, all := geminiinteractions.Text(contents)
	if !all {
		return nil, s.unrepresentable()
	}
	if err := interactionsContentLosses(contents, fmt.Sprintf("steps[%d]", s.next), s.items.ctx, &s.items.report); err != nil {
		return nil, err
	}
	return s.text(text)
}

func (s *interactionsUpstreamState) text(text string) ([]ResponsesSSEEvent, error) {
	events, err := s.items.emitTextDelta(text)
	if err == nil {
		// The emitter bounds the text before either reconstruction retains it.
		s.open.text.WriteString(text)
	}
	return events, err
}

func (s *interactionsUpstreamState) unrepresentable() error {
	return &UnrepresentableError{
		Protocol: string(UpstreamInteractions), Path: fmt.Sprintf("steps[%d]", s.next),
		Detail: "only text output can be represented for this client",
	}
}

// thought keeps a complete summary member for replay and shows its text. A
// thought_summary delta adds a member; adjacent and empty text members remain
// distinct even though the client displays their concatenated text.
func (s *interactionsUpstreamState) thought(content geminiinteractions.Content) ([]ResponsesSSEEvent, error) {
	path := fmt.Sprintf("steps[%d]", s.next)
	raw, err := json.Marshal(content)
	if err != nil {
		return nil, err
	}
	if err := s.items.chargeTotal(len(raw), "thought"); err != nil {
		return nil, err
	}
	if err := s.items.budget.addStateEntries(1); err != nil {
		return nil, interactionsWireError(err)
	}
	s.open.step.Summary = append(s.open.step.Summary, content)
	if content.Type != "text" {
		return nil, nil
	}
	text := *content.Text
	if text == "" {
		return nil, nil
	}
	switch caps := s.items.capabilities; {
	case caps.ProviderReasoningThinking:
		if !s.items.thoughtThinkingNoted {
			s.items.thoughtThinkingNoted = true
			if err := s.items.report.Note(FeatureProviderReasoningText, path, providerThinkingShownDetail); err != nil {
				return nil, err
			}
		}
		return s.items.emitThoughtText(text, path)
	case caps.ProviderReasoningText:
		if !s.items.thoughtTextNoted {
			s.items.thoughtTextNoted = true
			if err := s.items.report.Note(FeatureProviderReasoningText, path, chatProviderReasoningMappedDetail); err != nil {
				return nil, err
			}
		}
		return s.items.emitTextDelta(text)
	}
	return nil, s.items.loseThought(path)
}

func (s *interactionsUpstreamState) delta(d geminiinteractions.Delta) ([]ResponsesSSEEvent, error) {
	if s.open.step.Type == "user_input" {
		return nil, nil
	}
	want := map[string]string{"text": "model_output", "thought_summary": "thought", "thought_signature": "thought", "arguments_delta": "function_call"}
	if kind, modeled := want[d.Type]; modeled && kind != s.open.step.Type {
		return nil, interactionsWireError(fmt.Errorf("a %s delta on a %s step", d.Type, s.open.step.Type))
	}
	s.open.partial = s.open.step.Provider()
	switch d.Type {
	case "text":
		return s.text(*d.Text)
	case "thought_summary":
		if d.Content == nil {
			return nil, nil
		}
		return s.thought(*d.Content)
	case "thought_signature":
		signature := derefString(d.Signature)
		if err := s.items.chargeTotal(len(signature), "thought signature"); err != nil {
			return nil, err
		}
		// A step's own signature is its whole value when no fragment followed.
		if signature != "" && !s.open.signatureReplaced {
			s.open.step.Signature, s.open.signatureReplaced = "", true
		}
		s.open.step.Signature += signature
		return nil, nil
	case "arguments_delta":
		fragment := derefString(d.Arguments)
		if err := s.items.checkAccumulated(&s.open.arguments, len(fragment), "tool arguments"); err != nil {
			return nil, err
		}
		s.open.arguments.WriteString(fragment)
		return nil, nil
	case "text_annotation_delta":
		return nil, s.items.report.Lose(s.items.policy, FeatureGeminiGroundingMetadata, fmt.Sprintf("steps[%d].annotations", s.next),
			"text annotations cannot be reproduced for this client")
	}
	if s.open.step.Provider() {
		return nil, nil // stopProviderStep decides it with the step
	}
	return nil, s.unrepresentable()
}

func (s *interactionsUpstreamState) stop() ([]ResponsesSSEEvent, error) {
	var events []ResponsesSSEEvent
	var err error
	switch s.open.step.Type {
	case "model_output":
		events = s.items.closeOpenMessage()
		s.open.step.Content = []geminiinteractions.Content{{Type: "text", Text: new(s.open.text.String())}}
	case "thought":
		events, err = s.stopThought()
	case "function_call":
		events, err = s.call()
	case "user_input":
		return nil, nil
	default:
		return s.stopProviderStep()
	}
	if err != nil {
		return nil, err
	}
	if err := s.items.budget.addStateEntries(1); err != nil {
		return nil, interactionsWireError(err)
	}
	s.steps = append(s.steps, s.open.step)
	return events, nil
}

// stopProviderStep seals a whole step of the provider's own tools at its place,
// as the non-streaming decode does, so an Interactions target can re-insert it.
func (s *interactionsUpstreamState) stopProviderStep() ([]ResponsesSSEEvent, error) {
	if err := s.items.budget.addStateEntries(1); err != nil {
		return nil, interactionsWireError(err)
	}
	if !s.open.partial {
		raw := s.open.step.Raw
		if err := s.items.chargeTotal(len(raw), "provider step"); err != nil {
			return nil, err
		}
		events, ok, err := s.items.sealArtifact(reasoningInteractionProviderStep, raw)
		if err != nil {
			return nil, err
		}
		if ok {
			s.providerSteps = append(s.providerSteps, raw)
			return events, nil
		}
	}
	s.providerSteps = append(s.providerSteps, nil)
	return nil, s.loseProviderStep(s.next)
}

func (s *interactionsUpstreamState) stopThought() ([]ResponsesSSEEvent, error) {
	events := s.items.closeOpenReasoning()
	step := s.open.step
	path := fmt.Sprintf("steps[%d]", s.next)
	if step.Signature == "" {
		return events, loseInteractionsThought(step, path, s.items.ctx, &s.items.report)
	}
	raw, err := json.Marshal(step)
	if err != nil {
		return nil, err
	}
	sealed, ok, err := s.items.sealArtifact(reasoningInteractionStep, raw)
	if err != nil || ok {
		return append(events, sealed...), err
	}
	return events, loseInteractionsThought(step, path, s.items.ctx, &s.items.report)
}

// call emits a complete call. A step's own arguments are its whole value when
// no fragment followed.
func (s *interactionsUpstreamState) call() ([]ResponsesSSEEvent, error) {
	step := s.open.step
	arguments := s.open.arguments.String()
	if arguments == "" {
		arguments = string(step.Arguments)
	}
	if arguments == "" {
		arguments = "{}"
	}
	if !ParseToolArguments(arguments).IsObject {
		return nil, interactionsWireError(fmt.Errorf("the arguments of call %q are not a JSON object", step.ID))
	}
	s.open.step.Arguments = json.RawMessage(arguments)
	events, err := s.items.emitCall(step.ID, step.Name, arguments)
	if err != nil {
		return nil, err
	}
	// A call-step signature crosses as its own replay unit.
	if step.Signature != "" {
		artifact, err := json.Marshal(map[string]any{
			"step_type": step.Type, "step_id": step.ID, "signature": step.Signature,
		})
		if err != nil {
			return nil, err
		}
		sealed, ok, err := s.items.sealArtifact(reasoningInteractionsStepSignature, artifact)
		if err != nil {
			return nil, err
		}
		if ok {
			events = append(events, sealed...)
		} else if err := s.items.report.Lose(s.items.ctx.lossPolicy(), FeatureGeminiThoughtSignature,
			fmt.Sprintf("steps[%d]", s.next), "a step signature cannot be reproduced for this client"); err != nil {
			return nil, err
		}
	}
	return events, nil
}

// responsesSource produces typed Responses events from an upstream stream.
type responsesSource interface {
	// frame converts one upstream frame.
	frame(SSEEvent) ([]ResponsesSSEEvent, error)
	// end converts the end of the stream, or reports a truncation.
	end() ([]ResponsesSSEEvent, error)
	state() *geminiResponsesStreamState
}

// responsesSink renders typed Responses events for a client.
type responsesSink interface {
	render([]ResponsesSSEEvent) (convertedBatch, error)
	errorFrame(err error, sequence int64) (frameEvent, bool)
	begin() streamCallMark
	rollback(streamCallMark)
	conversionReport() *ConversionReport // nil when it has none
}

// composedConverter joins a source and a sink in memory.
type composedConverter struct {
	deliveryGate

	source      responsesSource
	sink        responsesSink
	streamError error
}

func (c *composedConverter) Convert(frame SSEEvent) (convertedBatch, error) {
	return c.call(func() ([]ResponsesSSEEvent, error) { return c.source.frame(frame) })
}

func (c *composedConverter) FinalizeEOF() (convertedBatch, error) { return c.call(c.source.end) }

// call converts all or nothing. The first failure latches.
func (c *composedConverter) call(convert func() ([]ResponsesSSEEvent, error)) (convertedBatch, error) {
	if c.streamError != nil {
		return convertedBatch{}, c.streamError
	}
	sourceMark, sinkMark := c.source.state().beginCall(), c.sink.begin()
	events, err := convert()
	var batch convertedBatch
	if err == nil {
		batch, err = c.sink.render(events)
	}
	if err == nil {
		batch.Terminal = c.source.state().terminalDone
		batch, err = c.gate(batch)
	}
	if err != nil {
		c.source.state().rollbackCall(sourceMark)
		c.sink.rollback(sinkMark)
		c.streamError = err
		return convertedBatch{}, err
	}
	c.source.state().commitCall()
	return batch, nil
}

func (c *composedConverter) ErrorEvent(err error) (frameEvent, bool) {
	return c.sink.errorFrame(err, c.nextDeliveredSequence())
}

func (c *composedConverter) ConversionReport() *ConversionReport {
	if report := c.sink.conversionReport(); report != nil {
		return mergeConversionReports(&c.source.state().report, report)
	}
	return &c.source.state().report
}

func (c *composedConverter) continuityTurns(requestTurns []CanonicalTurn, depth int) (string, []CanonicalTurn, int, int, bool) {
	if c.streamError != nil {
		return "", nil, 0, 0, false
	}
	return c.source.state().continuityTurns(requestTurns, depth)
}

// interactionsSource reads an Interactions stream.
type interactionsSource struct{ *interactionsUpstreamState }

func (s interactionsSource) state() *geminiResponsesStreamState { return s.items }

func (s interactionsSource) frame(frame SSEEvent) ([]ResponsesSSEEvent, error) {
	data := trimJSONSpace(frame.Data)
	if string(data) == "[DONE]" {
		if s.ended {
			s.items.continuation.endHop()
		}
		return s.end()
	}
	event, err := geminiinteractions.DecodeEvent(data)
	if err != nil {
		return nil, interactionsWireError(err)
	}
	if frame.Event != "" && frame.Event != event.EventType {
		return nil, interactionsWireError(fmt.Errorf("event name %q does not match its type %q", frame.Event, event.EventType))
	}
	var boundary []ResponsesSSEEvent
	if handle := s.items.continuation; handle != nil && handle.advanced {
		handle.advanced = false
		boundary = s.items.advanceContinuation()
		s.id, s.ended, s.next, s.steps, s.providerSteps = "", false, 0, nil, nil
		s.checkpointStatus, s.checkpointUsage = "", nil
	}
	events, err := s.convert(event)
	return append(boundary, events...), err
}

func (s interactionsSource) end() ([]ResponsesSSEEvent, error) {
	if !s.ended || s.items.continuation.hopUnanswered() {
		return nil, interactionsWireError(errStreamTruncated)
	}
	return nil, nil
}

// geminiSource reads a Gemini GenerateContent stream.
type geminiSource struct{ converter *geminiToResponsesConverter }

func (s geminiSource) state() *geminiResponsesStreamState { return s.converter.state }

func (s geminiSource) frame(frame SSEEvent) ([]ResponsesSSEEvent, error) {
	return s.converter.events(frame)
}

func (s geminiSource) end() ([]ResponsesSSEEvent, error) { return s.converter.state.FinalizeEOF() }

type noReport struct{}

func (noReport) begin() streamCallMark               { return streamCallMark{} }
func (noReport) rollback(streamCallMark)             {}
func (noReport) conversionReport() *ConversionReport { return nil }

// responsesClientSink serves a Responses client.
type responsesClientSink struct{ noReport }

func (responsesClientSink) render(events []ResponsesSSEEvent) (convertedBatch, error) {
	return marshalResponsesEvents(events)
}

func (responsesClientSink) errorFrame(err error, sequence int64) (frameEvent, bool) {
	return responsesErrorFrame(err, sequence)
}

// messagesClientSink serves a Messages client.
type messagesClientSink struct{ *anthropicResponsesStreamState }

func (s messagesClientSink) render(events []ResponsesSSEEvent) (convertedBatch, error) {
	var out []AnthropicStreamEvent
	for _, event := range events {
		converted, err := s.Convert(event)
		if err != nil {
			return convertedBatch{}, err
		}
		out = append(out, converted...)
	}
	return marshalAnthropicEvents(out)
}

func (messagesClientSink) errorFrame(err error, _ int64) (frameEvent, bool) {
	return anthropicErrorFrame(err)
}
func (s messagesClientSink) begin() streamCallMark               { return s.beginCall() }
func (s messagesClientSink) rollback(m streamCallMark)           { s.rollbackCall(m) }
func (s messagesClientSink) conversionReport() *ConversionReport { return &s.report }

// geminiClientSink serves a Gemini or an Interactions client.
type geminiClientSink struct{ *geminiStreamClientState }

func (s geminiClientSink) render(events []ResponsesSSEEvent) (convertedBatch, error) {
	return convertGeminiEvents(s.geminiStreamClientState, events)
}

func (s geminiClientSink) errorFrame(err error, _ int64) (frameEvent, bool) {
	return s.streamErrorFrame(err)
}
func (s geminiClientSink) begin() streamCallMark               { return s.beginCall() }
func (s geminiClientSink) rollback(m streamCallMark)           { s.rollbackCall(m) }
func (s geminiClientSink) conversionReport() *ConversionReport { return &s.report }

// interactionsEncoder spells Gemini chunks as Interactions stream events.
type interactionsEncoder struct {
	interaction geminiinteractions.Interaction
	started     bool
	called      bool
	open        string // type of the open step
	index       int
}

func newInteractionsEncoder(id, model string) *interactionsEncoder {
	return &interactionsEncoder{interaction: newInteraction(id, model)}
}

// setContinuation records the upstream continuation handle for the terminal.
func (e *interactionsEncoder) setContinuation(token string) {
	if token == "" {
		return
	}
	e.interaction.ContinuationToken = rawJSONString(token)
}

// encode renders chunks. It changes the encoder only when all of them render.
func (e *interactionsEncoder) encode(chunks []geminiResponse) (convertedBatch, error) {
	next := *e
	var batch convertedBatch
	for _, chunk := range chunks {
		for _, event := range next.chunk(chunk) {
			data, err := json.Marshal(event)
			if err != nil {
				return convertedBatch{}, err
			}
			if len(data) > maxGeneratedSSEFrameBytes {
				return convertedBatch{}, &SSEBoundError{Bound: maxGeneratedSSEFrameBytes}
			}
			batch.Events = append(batch.Events, frameEvent{Type: event.EventType, Data: data})
		}
		if chunk.Candidates[0].FinishReason != "" {
			batch.Events = append(batch.Events, frameEvent{Type: "done", Data: []byte("[DONE]")})
		}
	}
	*e = next
	return batch, nil
}

func (e *interactionsEncoder) chunk(chunk geminiResponse) (events []geminiinteractions.Event) {
	if !e.started {
		e.started = true
		created := e.interaction
		events = append(events, geminiinteractions.Event{EventType: "interaction.created", Interaction: &created})
	}
	for _, part := range chunk.Candidates[0].Content.Parts {
		events = append(events, e.part(part)...)
	}
	if finish := chunk.Candidates[0].FinishReason; finish != "" {
		events = append(events, e.stop()...)
		completed := e.interaction
		completed.Updated = interactionsTime()
		completed.Status = "completed"
		switch {
		case len(completed.ContinuationToken) != 0:
			completed.Status = "requires_continuation"
		case finish != "STOP":
			completed.Status = "incomplete"
		case e.called:
			completed.Status = "requires_action"
		}
		completed.Usage = renderInteractionsUsage(chunk.UsageMetadata)
		events = append(events, geminiinteractions.Event{EventType: "interaction.completed", Interaction: &completed})
	}
	return events
}

func (e *interactionsEncoder) part(part geminiPart) (events []geminiinteractions.Event) {
	delta := func(d geminiinteractions.Delta) {
		events = append(events, geminiinteractions.Event{EventType: "step.delta", Index: new(e.index), Delta: &d})
	}
	if call := part.FunctionCall; call != nil {
		e.called = true
		events = append(events, e.start(geminiinteractions.Step{
			Type: "function_call", ID: call.ID, Name: call.Name, Arguments: json.RawMessage("{}"),
		})...)
		delta(geminiinteractions.Delta{Type: "arguments_delta", Arguments: new(string(call.Args))})
		return append(events, e.stop()...)
	}
	kind := "model_output"
	if part.Thought != nil && *part.Thought {
		kind = "thought"
	}
	text := derefString(part.Text)
	if text == "" && part.ThoughtSignature == nil {
		return nil // the empty part that keeps Gemini accessors working
	}
	if e.open != kind {
		events = append(events, e.start(geminiinteractions.Step{Type: kind})...)
	}
	switch {
	case text == "":
	case kind == "thought":
		delta(geminiinteractions.Delta{Type: "thought_summary", Content: &geminiinteractions.Content{Type: "text", Text: &text}})
	default:
		delta(geminiinteractions.Delta{Type: "text", Text: &text})
	}
	if part.ThoughtSignature != nil {
		delta(geminiinteractions.Delta{Type: "thought_signature", Signature: part.ThoughtSignature})
		events = append(events, e.stop()...)
	}
	return events
}

func (e *interactionsEncoder) start(step geminiinteractions.Step) []geminiinteractions.Event {
	events := e.stop()
	e.open = step.Type
	return append(events, geminiinteractions.Event{EventType: "step.start", Index: new(e.index), Step: &step})
}

func (e *interactionsEncoder) stop() []geminiinteractions.Event {
	if e.open == "" {
		return nil
	}
	event := geminiinteractions.Event{EventType: "step.stop", Index: new(e.index)}
	e.open = ""
	e.index++
	return []geminiinteractions.Event{event}
}

// interactionsError is the error value of the dialect.
func interactionsError(e CanonicalAPIError) geminiinteractions.Error {
	code := e.Code
	if code == "" {
		code = strings.ReplaceAll(strings.ToLower(http.StatusText(e.Status)), " ", "_")
	}
	return geminiinteractions.Error{Code: code, Message: e.Message}
}

func interactionsStreamErrorFrame(err error) (frameEvent, bool) {
	value := interactionsError(normalizeCanonicalError(CanonicalAPIError{
		Status: http.StatusBadGateway, Message: boundedErrorMessage(err),
	}))
	payload, marshalErr := json.Marshal(geminiinteractions.Event{EventType: "error", Error: &value})
	if marshalErr != nil {
		return frameEvent{}, false
	}
	return frameEvent{Type: "error", Data: payload}, true
}
