package transcode

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"sync"
	"sync/atomic"
)

// Required copy primitive and lifecycle contract:
// https://github.com/joeycumines/sesame/blob/v0.1.1/stream/proxy.go
//
// SSE contracts:
// https://platform.claude.com/docs/en/build-with-claude/streaming
// https://platform.openai.com/docs/api-reference/responses-streaming

// SSEReader parses one SSE event at a time from an upstream stream, applying
// configurable line and frame bounds (the package defaults when unset).
type SSEReader struct {
	br                 *bufio.Reader
	lineMax            int
	frameMax           int
	subscriptionFrames *subscriptionFrameState
	pairResponses      bool
	// pending holds frames read ahead while a reasoning carrier collects its
	// following sibling announcements; pendingErr is delivered after them.
	pending    []SSEEvent
	pendingErr error
}

// NewSSEReaderWithLimits wraps r with explicit line and frame bounds. Zero
// values select the package defaults.
func NewSSEReaderWithLimits(r io.Reader, lineMax, frameMax int) *SSEReader {
	if lineMax <= 0 {
		lineMax = maxSSELineBytes
	}
	if frameMax <= 0 {
		frameMax = maxSSEFrameBytes
	}
	return &SSEReader{br: bufio.NewReader(r), lineMax: lineMax, frameMax: frameMax}
}

// maxPairedItemIDs bounds the sibling announcements one reasoning carrier may
// collect, so a pathological stream cannot grow the read-ahead without limit.
const maxPairedItemIDs = 32

// Next returns the next SSE event, or io.EOF at the end of the stream.
func (r *SSEReader) Next() (SSEEvent, error) {
	var frame SSEEvent
	var err error
	switch {
	case len(r.pending) > 0:
		frame = r.pending[0]
		r.pending = r.pending[1:]
		// The parser delivers a final frame together with its error; keep
		// that pairing when the queued frames drain.
		if len(r.pending) == 0 && r.pendingErr != nil {
			err, r.pendingErr = r.pendingErr, nil
		}
	default:
		frame, err = r.nextVisibleFrame()
	}
	if !r.pairResponses || err != nil || !responsesReasoningDone(frame) {
		return frame, err
	}
	// Collect every following sibling announcement: a parallel-call turn
	// announces its calls consecutively before any of their deltas, so a
	// single-frame peek recorded only the first sibling and a later pruned
	// sibling left the reasoning unpaired. The read-ahead stays bounded and
	// the frames are replayed in order.
	var ids []pairedItemID
	for len(ids) < maxPairedItemIDs {
		next, nextErr := r.nextVisibleFrame()
		r.pending = append(r.pending, next)
		if nextErr != nil {
			// Deliver the error with the last queued frame, exactly as the
			// SSE parser pairs a final frame with io.EOF.
			r.pendingErr = nextErr
			break
		}
		id := responsesFollowingItemID(next)
		if id.ID == "" {
			break
		}
		ids = append(ids, id)
	}
	frame.PairedItemIDs = ids
	return frame, nil
}

func (r *SSEReader) nextVisibleFrame() (SSEEvent, error) {
	for {
		frame, err := r.nextFrame()
		if r.subscriptionFrames == nil || (err != nil && !errors.Is(err, io.EOF)) {
			return frame, err
		}
		frame, processErr := r.subscriptionFrames.process(frame)
		if processErr != nil {
			return SSEEvent{}, processErr
		}
		if len(frame.Data) != 0 || err != nil {
			return frame, err
		}
	}
}

func (r *SSEReader) nextFrame() (SSEEvent, error) {
	if r.lineMax == 0 {
		return readSSEEvent(r.br)
	}
	return readSSEEventLimited(r.br, r.lineMax, r.frameMax)
}

// errStreamTruncated marks a stream that ended before a terminal condition.
// It distinguishes an upstream that stopped sending (an upstream failure)
// from a local conversion error on a live stream (neither success nor
// failure).
var errStreamTruncated = errors.New("upstream stream ended before a terminal condition")

// convertedBatch is one conversion output: the frames to write downstream and
// whether the source stream reached its terminal condition.
type convertedBatch struct {
	Events   []frameEvent
	Terminal bool

	// staged holds the serialized frames of a batch the converter admitted
	// inside its own call (see deliveryGate). admitted reports that the
	// admission ran, so the reader does not admit the batch a second time.
	staged   []byte
	admitted bool
}

// frameConverter converts one upstream SSE event into downstream frames.
// FinalizeEOF is called when the upstream stream ends and must either emit a
// legitimate held terminal event or return a truncation/conversion error. It
// must never fabricate success when the source stream ended before a terminal
// condition.
type frameConverter interface {
	Convert(frame SSEEvent) (convertedBatch, error)

	FinalizeEOF() (convertedBatch, error)

	// ErrorEvent returns the client-dialect error event frame for a
	// conversion error, or ok=false when no error event can be emitted.
	// When the stream has already started with 200, the convertingReader
	// appends this frame before surfacing the error so the client receives
	// an explicit error terminal rather than a silent clean EOF.
	ErrorEvent(err error) (frameEvent, bool)

	// ConversionReport returns the accumulated approved losses of the
	// conversion (never nil), so the handler can log response-side losses
	// with the same fidelity as request-side losses.
	ConversionReport() *ConversionReport
}

// convertingReader adapts a frameConverter into an io.Reader that emits
// downstream SSE frames. It provides the terminal-state semantics the handler
// relies on:
//
//   - a converter-declared terminal batch drains completely, then the reader
//     returns io.EOF immediately (stopAfterDrain) even when the upstream
//     keeps the connection open after [DONE];
//   - malformed or oversized upstream frames surface through Read as errors
//     (with a client-dialect error event appended); they are never silently
//     skipped or turned into success;
//   - Err, SawTerminal, and SawErrorEvent expose the conversion state to the
//     outcome classifier.
type convertingReader struct {
	mu sync.Mutex

	// failureObserved publishes a failed read or conversion without taking mu,
	// which Read holds while waiting for upstream bytes. The shutdown path
	// uses it before closing the body to distinguish a failure already seen
	// from one caused by that closure.
	failureObserved atomic.Bool

	source *SSEReader
	conv   frameConverter
	buf    bytes.Buffer

	// onTerminal, when set, runs once before the first bytes of a batch that
	// ends the stream without an error leave Read. Conversion is complete by
	// then, but nothing of that batch has reached the client.
	onTerminal func()

	stopAfterDrain bool
	err            error
	sawTerminal    bool
	sawErrorEvent  bool

	// sawUpstreamErrorFrame is set when the error frame came from real
	// upstream data (converted), not from a local truncation/conversion
	// error. Genuine upstream error frames are definitive upstream outcomes
	// even when the client cancels concurrently.
	sawUpstreamErrorFrame bool

	// upstreamBodyError is set when the stored error came from the SOURCE
	// reader (the upstream body) rather than from the converter: a raw
	// non-EOF body read failure is an upstream body/protocol failure,
	// matching the non-streaming path.
	upstreamBodyError bool

	// generatedFrameMax and generatedBatchMax bound the outbound frames and
	// terminal batches (the configured GeneratedSSEFrameBytes /
	// GeneratedSSEBatchBytes). generatedTotal bounds the
	// exchange-wide generated bytes. errorMessageMax bounds the error text
	// embedded in client-dialect error frames (ErrorMessageBytes).
	generatedFrameMax int
	generatedBatchMax int
	generatedTotal    int64
	errorMessageMax   int
}

// newConvertingReader wraps the source reader and converter. Zero generated
// limits select the package defaults.
// newConvertingReaderWithLimits wraps the source reader and converter with
// explicit generated-frame, generated-batch, and error-message bounds.
func newConvertingReaderWithLimits(
	source *SSEReader,
	conv frameConverter,
	generatedFrameMax int,
	generatedBatchMax int,
	errorMessageMax int,
) *convertingReader {
	if generatedFrameMax <= 0 {
		generatedFrameMax = DefaultGeneratedSSEFrameBytes
	}
	if generatedBatchMax <= 0 {
		generatedBatchMax = DefaultGeneratedSSEBatchBytes
	}
	if errorMessageMax <= 0 {
		errorMessageMax = DefaultErrorMessageBytes
	}
	r := &convertingReader{
		source:            source,
		conv:              conv,
		generatedFrameMax: generatedFrameMax,
		generatedBatchMax: generatedBatchMax,
		errorMessageMax:   errorMessageMax,
	}
	if gated, ok := conv.(deliveryAware); ok {
		gated.installDelivery(r.admit)
	}
	return r
}

// Read returns the next chunk of downstream SSE bytes.
func (r *convertingReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for r.buf.Len() == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.stopAfterDrain {
			r.err = io.EOF
			return 0, io.EOF
		}

		sourceEvent, err := r.source.Next()
		if err != nil && !errors.Is(err, io.EOF) {
			var unsupported *UnsupportedFeatureError
			localRefusal := errors.As(err, &unsupported)
			if frameErr := r.appendErrorEvent(err); frameErr != nil {
				err = frameErr
			}
			// Policy refusal originates locally even when it is discovered by
			// the subscription frame reader, and must not trip the breaker.
			r.upstreamBodyError = !localRefusal
			r.err = err
			// Drain the appended error frame before surfacing the error.
			continue
		}

		// The parser delivers a pending frame at end of stream together with
		// io.EOF (data+EOF convention). Convert it before finalizing so the
		// final upstream event is never dropped.
		if sourceEvent.Data != nil {
			batch, err := r.conv.Convert(sourceEvent)
			if err != nil {
				if frameErr := r.appendErrorEvent(err); frameErr != nil {
					err = frameErr
				}
				r.err = err
				// Drain the appended error frame before surfacing the error.
				continue
			}
			if err := r.appendBatch(batch); err != nil {
				if frameErr := r.appendErrorEvent(err); frameErr != nil {
					err = frameErr
				}
				r.err = err
				// Drain the appended error frame before surfacing the error.
				continue
			}
			if batch.Terminal {
				r.stopAfterDrain = true
			}
		}

		if errors.Is(err, io.EOF) {
			batch, finalErr := r.conv.FinalizeEOF()
			if finalErr != nil {
				// The EOF failure keeps its own identity for the outcome
				// classifier and the client-facing error event: a genuine
				// truncation is marked errStreamTruncated by the truncation
				// sites themselves, a generated-bound refusal keeps
				// *SSEBoundError, and any other typed failure (policy
				// refusal, unrepresentable output, usage arithmetic, upstream
				// wire) passes through unwrapped — never relabeled a
				// truncation.
				if frameErr := r.appendErrorEvent(finalErr); frameErr != nil {
					finalErr = frameErr
				}
				r.err = finalErr
				// Drain the appended error frame before surfacing the error.
				continue
			}
			if err := r.appendBatch(batch); err != nil {
				if frameErr := r.appendErrorEvent(err); frameErr != nil {
					err = frameErr
				}
				r.err = err
				// Drain the appended error frame before surfacing the error.
				continue
			}
			r.stopAfterDrain = true
			continue
		}
	}

	if r.onTerminal != nil && r.sawTerminal && !r.sawErrorEvent && r.err == nil {
		r.onTerminal()
		r.onTerminal = nil
	}
	return r.buf.Read(p)
}

// stop ends conversion: once it returns, no Read converts another frame or runs
// onTerminal.
func (r *convertingReader) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onTerminal = nil
	if r.err == nil {
		r.err = errStreamWriterSealed
	}
}

// appendErrorEvent appends the converter's client-dialect error event frame
// so a failed stream terminates explicitly instead of a silent clean EOF. A
// typed conversion error carrying upstream provenance is real upstream data:
// the exchange is a definitive upstream outcome, never a local conversion
// failure.
func (r *convertingReader) appendErrorEvent(err error) error {
	// Publish the failure before formatting its client event: shutdown must
	// preserve an observed failure even while that formatting is in progress.
	r.failureObserved.Store(true)
	// The configured error-message bound applies before the frame renders
	// (the converter's own package-default bound remains as defense).
	if r.errorMessageMax > 0 {
		err = truncateErrorText(err, r.errorMessageMax)
	}
	frame, ok := r.conv.ErrorEvent(err)
	if !ok {
		return nil
	}
	if err := writeFrameBytesBounded(&r.buf, frame, r.generatedFrameMax); err != nil {
		return err
	}
	r.sawErrorEvent = true
	if isUpstreamConversionError(err) {
		r.sawUpstreamErrorFrame = true
	}
	return nil
}

// isUpstreamConversionError reports whether the conversion error carries
// upstream provenance: the error came from real upstream data that failed
// conversion, not from a local decode/render/validation step. Corrupt
// upstream wire (UpstreamWireError) is always upstream; a
// StreamConversionError is upstream only when its provenance says so. A
// genuine truncation is NOT an upstream error frame: the error event is
// generated locally when the upstream stops sending, so a concurrent
// client cancel must still classify as a client abort, not an upstream
// failure.
func isUpstreamConversionError(err error) bool {
	if errors.Is(err, errStreamTruncated) {
		return false
	}
	if _, ok := errors.AsType[*UpstreamWireError](err); ok {
		return true
	}
	var convErr *StreamConversionError
	if !errors.As(err, &convErr) {
		return false
	}
	switch convErr.Provenance {
	case ProvenanceUpstreamHTTP,
		ProvenanceUpstreamTransportError,
		ProvenanceUpstreamBodyError:
		return true
	default:
		return false
	}
}

// admit stages a converted batch for delivery. Every frame must fit the
// generated-frame bound, the staged batch the generated-batch bound, and the
// exchange-wide total the generated total bound. A batch that passes returns
// its serialized frames and is charged to the total; a refused batch is not
// charged. The admission runs inside the converter call that produced the batch
// (see deliveryGate), so a refusal rolls that call back.
func (r *convertingReader) admit(batch convertedBatch) ([]byte, error) {
	var staged bytes.Buffer
	for _, event := range batch.Events {
		if err := writeFrameBytesBounded(&staged, event, r.generatedFrameMax); err != nil {
			return nil, err
		}
	}
	if staged.Len() > r.generatedBatchMax {
		return nil, &SSEBoundError{Bound: r.generatedBatchMax}
	}
	if r.generatedTotal+int64(staged.Len()) > maxStreamGeneratedBytes {
		return nil, &SSEBoundError{Bound: int(maxStreamGeneratedBytes)}
	}
	r.generatedTotal += int64(staged.Len())
	return staged.Bytes(), nil
}

// appendBatch delivers a converted batch into the downstream buffer and records
// its terminal and error state. A batch the converter admitted inside its call
// is already staged; any other batch is admitted here. A terminal batch sets
// sawTerminal only once it is buffered, so a success terminal never escapes
// ahead of a size refusal.
func (r *convertingReader) appendBatch(batch convertedBatch) error {
	staged := batch.staged
	if !batch.admitted {
		var err error
		if staged, err = r.admit(batch); err != nil {
			return err
		}
	}
	_, _ = r.buf.Write(staged)
	for _, event := range batch.Events {
		if event.Type == "error" {
			r.sawErrorEvent = true
			// A frame emitted by the converter is real upstream data; a
			// locally generated truncation error event is not.
			r.sawUpstreamErrorFrame = true
		}
	}
	if batch.Terminal {
		r.sawTerminal = true
	}
	return nil
}

// Err returns the first conversion or read error, or io.EOF once the stream
// has terminated cleanly.
func (r *convertingReader) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// SawTerminal reports whether a success or failure terminal condition was
// reached.
func (r *convertingReader) SawTerminal() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sawTerminal
}

// SawErrorEvent reports whether an error event was emitted downstream.
func (r *convertingReader) SawErrorEvent() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sawErrorEvent
}

// SawUpstreamErrorFrame reports whether the error event originated from real
// upstream data rather than a local truncation or conversion error.
func (r *convertingReader) SawUpstreamErrorFrame() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sawUpstreamErrorFrame
}

// UpstreamBodyError reports whether the stored error came from the upstream
// body source rather than from the converter.
func (r *convertingReader) UpstreamBodyError() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.upstreamBodyError
}

// truncateErrorText wraps err so its Error() text is bounded to max bytes.
// The wrapped error keeps its identity (errors.As still sees the original)
// while every client-visible rendering is truncated.
func truncateErrorText(err error, max int) error {
	message := err.Error()
	// BoundErrorMessage is the one rune-safe truncation helper (the cut lands
	// on a rune boundary); slicing raw bytes here could split a multibyte
	// rune and emit U+FFFD mojibake downstream.
	truncated := BoundErrorMessage(message, max)
	if truncated == message {
		return err
	}
	return truncatedError{err: err, text: truncated}
}

type truncatedError struct {
	err  error
	text string
}

func (e truncatedError) Error() string { return e.text }
func (e truncatedError) Unwrap() error { return e.err }
