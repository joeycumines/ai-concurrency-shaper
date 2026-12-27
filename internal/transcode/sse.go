package transcode

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// SSE processing model:
// https://html.spec.whatwg.org/multipage/server-sent-events.html
// https://platform.claude.com/docs/en/build-with-claude/streaming

// maxSSELineBytes bounds a single SSE line. Data payloads are typically a few
// hundred bytes; anything longer is treated as an upstream protocol violation
// that terminates the exchange.
const maxSSELineBytes = 1 << 20

// maxSSEFrameBytes bounds the total data payload of one SSE event read from
// the upstream wire. Generated downstream frames are bounded separately by
// maxGeneratedSSEFrameBytes, which derives from the exchange accumulated
// total and the request echo bound (see limits.go).
const maxSSEFrameBytes = 1 << 20

// errSSELineOversized is returned by readSSELine when a line exceeds
// maxSSELineBytes. The caller must report the violation as fatal for the
// exchange: a corrupt frame must never be skipped so a later terminal event
// can turn it into a shortened successful stream.
var errSSELineOversized = errors.New("SSE line exceeds maximum size")

// SSEBoundError is the typed error for an SSE line or frame exceeding its
// configured bound. The converting reader classifies it as an upstream
// body/protocol failure — the upstream stream is corrupt — never as a local
// conversion failure.
type SSEBoundError struct {
	// Line is true for a line bound violation, false for a frame bound
	// violation.
	Line bool
	// Bound is the violated limit in bytes.
	Bound int
}

func (e *SSEBoundError) Error() string {
	what := "frame"
	if e.Line {
		what = "line"
	}
	return fmt.Sprintf("SSE %s exceeds the maximum size of %d bytes", what, e.Bound)
}

// SSEEvent is one parsed SSE event: the event name (empty when not
// specified) and the joined data payload.
type SSEEvent struct {
	Event string
	Data  []byte
	// PairedItemIDs are authenticated replay metadata from a following
	// Responses output item announcement, never an SSE wire member.
	PairedItemIDs []pairedItemID
}

// readSSEEvent reads the next SSE event from r with the package default
// bounds.
func readSSEEvent(r *bufio.Reader) (SSEEvent, error) {
	return readSSEEventLimited(r, maxSSELineBytes, maxSSEFrameBytes)
}

// readSSEEventLimited reads the next SSE event from r. A frame is terminated
// by a blank line; consecutive data: lines are joined with a newline. The
// event name, id:, retry:, and comment lines are captured but do not
// terminate the stream. EOF with a pending frame returns that frame together
// with io.EOF (the data+EOF convention), so a successful read always consumes
// input.
//
// Bounds: every line is capped at lineMax and every frame payload at
// frameMax. Exceeding either is FATAL for the exchange: a typed SSEBoundError
// is returned immediately and the frame is never skipped or continued. A
// following valid terminal event must never turn a size violation into a
// shortened successful stream.
func readSSEEventLimited(r *bufio.Reader, lineMax, frameMax int) (SSEEvent, error) {
	var event SSEEvent
	var data []byte
	for {
		line, err := readSSELine(r, lineMax)
		if errors.Is(err, errSSELineOversized) {
			// The active frame contains an oversized line: the frame is
			// corrupt. Report the typed size error immediately; the
			// converting reader emits a client-dialect error event and
			// classifies the exchange as an upstream body/protocol failure.
			return SSEEvent{}, &SSEBoundError{Line: true, Bound: lineMax}
		}
		if line == "" && err != nil {
			// EOF (or read error) after the last line: flush the pending
			// frame together with the error, never as a no-progress nil
			// return.
			if errors.Is(err, io.EOF) {
				if len(data) > 0 {
					event.Data = data
					return event, io.EOF
				}
				return SSEEvent{}, io.EOF
			}
			return SSEEvent{}, err
		}
		if line == "" {
			if len(data) > 0 {
				event.Data = data
				return event, nil
			}
			// A blank line with no data discards any accumulated event name
			// (e.g. "event: x" followed immediately by the frame boundary)
			// so the next frame cannot inherit a stale name.
			event.Event = ""
			continue
		}

		switch {
		case strings.HasPrefix(line, "event:"):
			event.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			if len(event.Event) > lineMax {
				return SSEEvent{}, &SSEBoundError{Line: true, Bound: lineMax}
			}

		case strings.HasPrefix(line, "data:"):
			payload := strings.TrimPrefix(line, "data:")
			payload = strings.TrimPrefix(payload, " ")
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, payload...)
			if len(data) > frameMax {
				// The frame payload exceeded its bound: fatal for the
				// exchange. The accumulated frame is corrupt and must never
				// be skipped so a later terminal event can complete the
				// stream.
				return SSEEvent{}, &SSEBoundError{Line: false, Bound: frameMax}
			}

		default:
			// id:, retry:, comments, and malformed lines are ignored.
		}
	}
}

// readSSELine reads one line, without growing past lineMax, handling all
// three SSE line terminators defined by the HTML spec: LF, CR, and CRLF
// Oversized lines are consumed and reported as
// errSSELineOversized so the frame parser can report the size violation as
// fatal.
func readSSELine(r *bufio.Reader, lineMax int) (string, error) {
	var line []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				return "", io.EOF
			}
			return string(line), err
		}
		if b == '\r' {
			// CRLF is a single line ending: consume a following LF if
			// present.
			if next, perr := r.ReadByte(); perr == nil && next != '\n' {
				_ = r.UnreadByte()
			}
			return string(line), nil
		}
		if b == '\n' {
			return string(line), nil
		}
		line = append(line, b)
		if len(line) > lineMax {
			// Consume the rest of the oversized line.
			for {
				b, err := r.ReadByte()
				if err != nil {
					break
				}
				if b == '\n' {
					break
				}
				if b == '\r' {
					if next, perr := r.ReadByte(); perr == nil && next != '\n' {
						_ = r.UnreadByte()
					}
					break
				}
			}
			return "", errSSELineOversized
		}
	}
}

// validateEventNameMatchesJSONType verifies that the SSE event name equals the
// JSON "type" tag of the data payload. Responses streams require this
// equality; Anthropic streams carry a type tag without an event name.
func validateEventNameMatchesJSONType(event SSEEvent) error {
	if event.Event == "" {
		return nil
	}
	var probe struct {
		Type string `json:"type"`
	}
	if err := wire.DecodeTolerant(event.Data, &probe); err != nil {
		return fmt.Errorf("SSE data is not JSON: %w", err)
	}
	if event.Event != probe.Type {
		return fmt.Errorf(
			"SSE event name %q does not match JSON type %q",
			event.Event,
			probe.Type,
		)
	}
	return nil
}

// frameEvent is one converted SSE frame ready for downstream writing. Type is
// the SSE event name (and JSON type tag); Data is the JSON payload.
type frameEvent struct {
	Type string
	Data []byte
}

// writeFrameBytes writes one complete SSE frame ("event: ...\ndata: ...\n\n")
// into buf. The frame is written in a single buffer so downstream writers
// flush exactly one complete event per Write call. A frame whose total size
// exceeds the frame bound (data payload plus the event name and framing
// overhead) is a typed frame error: the generated downstream wire must be
// bounded like the input wire.
// writeFrameBytesBounded writes one SSE frame bounded by max bytes. The
// bound covers the type and data payloads plus the framing overhead.
func writeFrameBytesBounded(buf *bytes.Buffer, event frameEvent, max int) error {
	total := len(event.Data) + len(event.Type) + 16
	if total > max {
		return &SSEBoundError{Bound: max}
	}
	if event.Type != "" {
		_, _ = buf.WriteString("event: " + event.Type + "\n")
	}
	_, _ = buf.WriteString("data: ")
	_, _ = buf.Write(event.Data)
	_, _ = buf.WriteString("\n\n")
	return nil
}
