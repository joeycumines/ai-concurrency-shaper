package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/joeycumines/sesame/stream"
)

// Required copy primitive and lifecycle contract:
// https://github.com/joeycumines/sesame/blob/v0.1.1/stream/proxy.go
//
// SSE contracts:
// https://platform.claude.com/docs/en/build-with-claude/streaming
// https://platform.openai.com/docs/api-reference/responses-streaming

// streamLocal is the local side of stream.Proxy: an explicit EOF request
// source (the converted request body was already submitted by RoundTrip) and
// the sealed downstream writer.
type streamLocal struct {
	// The converted request body was already sent by RoundTrip. Use an
	// explicit EOF source rather than reusing an exhausted client body.
	requestEOF io.Reader
	response   io.Writer
}

func (s *streamLocal) Read(p []byte) (int, error) {
	return s.requestEOF.Read(p)
}

func (s *streamLocal) Write(p []byte) (int, error) {
	return s.response.Write(p)
}

// streamRemote is the remote side of stream.Proxy: the translated upstream
// response reader. No request bytes remain to be sent during response
// translation.
type streamRemote struct {
	response io.Reader
}

func (s *streamRemote) Read(p []byte) (int, error) {
	return s.response.Read(p)
}

// No request bytes remain to be sent during response translation.
func (s *streamRemote) Write(p []byte) (int, error) {
	return len(p), nil
}

// This is the request-side soft close required by the stream.Proxy adapter.
// The actual HTTP response body is closed explicitly by the handler after the
// copy boundary returns.
func (s *streamRemote) Close() error {
	return nil
}

// streamObservation is the complete set of signals used to classify the
// stream outcome. It is gathered after the copy boundary returns and the
// writer is sealed.
type streamObservation struct {
	ReaderErr error
	WriterErr error
	CopyErr   error
	SealErr   error
	CloseErr  error

	ClientContextErr error
	SawTerminal      bool
	SawErrorEvent    bool

	// SawUpstreamErrorFrame reports whether the error event originated from
	// real upstream data (a converted upstream error frame) rather than a
	// local truncation or conversion error.
	SawUpstreamErrorFrame bool

	// UpstreamBodyError reports whether the stored reader error came from
	// the upstream body source (a raw non-EOF read failure) rather than
	// from the converter.
	UpstreamBodyError bool

	// ReaderFailedBeforeClose records a failure published before the handler
	// closed the upstream body. A later downstream cancellation cannot turn
	// that existing failure into a consequence of shutdown.
	ReaderFailedBeforeClose bool

	// DownstreamCanceled means a failed keepalive stopped the copy. Closing
	// its upstream body may produce a read error, but that shutdown error
	// is not an independent upstream failure.
	DownstreamCanceled bool
}

var errDownstreamStreamCanceled = errors.New("transcode stream canceled after downstream write failure")

// runTranslatedStream runs the mandated stream.Proxy copy boundary exactly
// once and then performs the handler-owned shutdown sequence: atomically stop
// new downstream writes, cancel the child context, close the upstream body,
// and seal the writer so no further ResponseWriter operation is possible
// after return.
func runTranslatedStream(
	parent context.Context,
	dst http.ResponseWriter,
	upstreamBody io.ReadCloser,
	convertedReader *convertingReader,
	pingInterval time.Duration,
) streamObservation {
	copyCtx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)

	writer := newSealedSSEWriter(dst)

	if pingInterval > 0 {
		// Ends with copyCtx; a ping that loses the race with the end of the
		// stream is stopped by the sealed writer.
		go func() {
			ticker := time.NewTicker(pingInterval)
			defer ticker.Stop()
			for {
				select {
				case <-copyCtx.Done():
					return
				case <-ticker.C:
					if writer.WritePing() != nil {
						// A ResponseWriter need not cancel the request when it
						// fails. Stop a silent upstream here and retain the cause
						// so the resulting body closure is classified correctly.
						cancel(errDownstreamStreamCanceled)
						return
					}
				}
			}
		}()
	}

	local := &streamLocal{
		requestEOF: http.NoBody,
		response:   writer,
	}
	remote := &streamRemote{
		response: convertedReader,
	}

	// stream.Proxy remains the required copy/cancellation primitive.
	copyErr := stream.Proxy(copyCtx, local, remote)

	// First prevent any new downstream operation, then terminate upstream work,
	// then wait for an operation already inside Write/Flush to leave.
	writer.StopAccepting()
	cancel(nil)
	readerFailedBeforeClose := convertedReader.failureObserved.Load()
	closeErr := upstreamBody.Close()
	sealErr := writer.Seal()

	return streamObservation{
		ReaderErr:               convertedReader.Err(),
		WriterErr:               writer.firstErr,
		CopyErr:                 copyErr,
		SealErr:                 sealErr,
		CloseErr:                closeErr,
		ClientContextErr:        parent.Err(),
		SawTerminal:             convertedReader.SawTerminal(),
		SawErrorEvent:           convertedReader.SawErrorEvent(),
		SawUpstreamErrorFrame:   convertedReader.SawUpstreamErrorFrame(),
		UpstreamBodyError:       convertedReader.UpstreamBodyError(),
		ReaderFailedBeforeClose: readerFailedBeforeClose,
		DownstreamCanceled:      errors.Is(context.Cause(copyCtx), errDownstreamStreamCanceled),
	}
}

// isSSEBoundError reports whether the error is a typed SSE line or frame
// bound violation. An upstream that sends a line or frame beyond the
// configured bounds has a corrupt body: the exchange is an upstream
// body/protocol failure, never a local conversion failure.
func isSSEBoundError(err error) bool {
	var boundErr *SSEBoundError
	return errors.As(err, &boundErr)
}

// streamOutcome classifies the stream into one of the outcome buckets the
// breaker and metrics rely on.
type streamOutcome uint8

const (
	streamOutcomeSuccess streamOutcome = iota
	streamOutcomeClientAbort
	streamOutcomeUpstreamFailure
	streamOutcomeLocalConversionFailure
	streamOutcomeDownstreamFailure
)

func (o streamOutcome) String() string {
	switch o {
	case streamOutcomeSuccess:
		return "success"
	case streamOutcomeClientAbort:
		return "client_abort"
	case streamOutcomeUpstreamFailure:
		return "upstream_failure"
	case streamOutcomeLocalConversionFailure:
		return "local_conversion_failure"
	case streamOutcomeDownstreamFailure:
		return "downstream_failure"
	default:
		return "unknown"
	}
}

// classifyStreamObservation maps the observation to an outcome using explicit
// provenance, never status-code guessing. A client abort is neither success
// nor failure; a local conversion failure is not an upstream failure.
//
// A client cancellation that interrupts an incomplete exchange (upstream
// body cut off, local truncation error event, downstream write failure, or
// copy abort) is a client abort, not an upstream failure: the client's
// disconnect caused the interruption. Only a genuine upstream error frame —
// real upstream data — is a definitive upstream failure regardless of a
// concurrent cancellation.
func classifyStreamObservation(o streamObservation) streamOutcome {
	// A genuine upstream error event (converted upstream data) is a
	// definitive upstream outcome, independent of any concurrent client
	// cancellation.
	if o.SawUpstreamErrorFrame {
		return streamOutcomeUpstreamFailure
	}
	if o.DownstreamCanceled && !o.ReaderFailedBeforeClose {
		if o.ClientContextErr != nil {
			return streamOutcomeClientAbort
		}
		return streamOutcomeDownstreamFailure
	}
	// A locally generated error event is a truncation (the upstream stopped
	// sending — an upstream body failure), a raw upstream body read failure
	// (connection reset, read timeout — an upstream body failure, matching
	// the non-streaming path), a size violation (the upstream sent a line or
	// frame beyond the configured bounds — an upstream body/protocol
	// failure), or a conversion error on a live stream (neither success nor
	// failure, matching the non-streaming path). An aborted exchange is
	// never a failure.
	if o.SawErrorEvent {
		if o.ClientContextErr != nil {
			return streamOutcomeClientAbort
		}
		if errors.Is(o.ReaderErr, errContinuationHopLocal) {
			// The read failure is a hop that never reached upstream: local.
			return streamOutcomeLocalConversionFailure
		}
		if o.UpstreamBodyError ||
			errors.Is(o.ReaderErr, errStreamTruncated) ||
			isSSEBoundError(o.ReaderErr) {
			return streamOutcomeUpstreamFailure
		}
		return streamOutcomeLocalConversionFailure
	}
	if o.WriterErr != nil || o.SealErr != nil {
		if o.ClientContextErr != nil {
			return streamOutcomeClientAbort
		}
		return streamOutcomeDownstreamFailure
	}
	if o.ReaderErr != nil && !errors.Is(o.ReaderErr, io.EOF) {
		if o.ClientContextErr != nil {
			return streamOutcomeClientAbort
		}
		if errors.Is(o.ReaderErr, errContinuationHopLocal) {
			// A hop that failed before reaching upstream is a local failure.
			return streamOutcomeLocalConversionFailure
		}
		return streamOutcomeUpstreamFailure
	}
	if o.CopyErr != nil {
		if o.ClientContextErr != nil {
			return streamOutcomeClientAbort
		}
		if errors.Is(o.CopyErr, errContinuationHopLocal) {
			return streamOutcomeLocalConversionFailure
		}
		return streamOutcomeUpstreamFailure
	}
	if !o.SawTerminal {
		return streamOutcomeLocalConversionFailure
	}
	return streamOutcomeSuccess
}
