package transcode

import (
	"context"
	"errors"
	"slices"
)

// envelopeExchange is the per-exchange state the envelope operations share.
type envelopeExchange struct {
	// requestContext ends the reference-store operations with the client's
	// request.
	requestContext context.Context
	// instructionTurns is DecodeResult.InstructionTurns for this request.
	instructionTurns int
	// sealFailures names each distinct reason an artifact was not sealed.
	sealFailures []string
}

// storeContext bounds a reference-store operation to the client's request.
func (e *envelopeExchange) storeContext() context.Context {
	if e.requestContext == nil {
		return context.Background()
	}
	return e.requestContext
}

// noteSealFailure keeps a seal failure's reason for the operator log. The
// reason is a fixed label, never the error text: a store error can name its
// address.
func (e *envelopeExchange) noteSealFailure(reason string) {
	if !slices.Contains(e.sealFailures, reason) {
		e.sealFailures = append(e.sealFailures, reason)
	}
}

// sealFailureEvent classifies a failed seal.
func sealFailureEvent(err error, decoded int) EnvelopeEvent {
	event := EnvelopeEvent{Op: EnvelopeOpSeal, Outcome: EnvelopeOutcomeReject, Reason: EnvelopeReasonMalformed, Bytes: decoded}
	switch {
	case errors.Is(err, errEnvelopeArtifactTooLarge):
		event.Outcome, event.Reason = EnvelopeOutcomeMiss, ReasoningEnvelopeMissSizeLimit
	case errors.Is(err, errEnvelopeStore):
		event.Outcome, event.Reason = EnvelopeOutcomeMiss, EnvelopeReasonReferenceStore
	}
	return event
}

// envelopeHistory digests a request's history for prefix binding in the order
// every request of one conversation shares.
//
// Instruction turns belong to one request: the continuity store does not retain
// them, so a follow-up's own instructions sit after a longer retained chain than
// the sealing request's did. They are digested first, which keeps them bound at
// a position that does not move.
type envelopeHistory struct {
	request      CanonicalRequest
	retained     int
	instructions int
}

func newEnvelopeHistory(request *CanonicalRequest, instructions int) *envelopeHistory {
	h := &envelopeHistory{request: *request, retained: request.RetainedTurns, instructions: instructions}
	if h.retained > 0 && instructions > 0 {
		own := h.retained + instructions
		h.request.Turns = slices.Concat(request.Turns[h.retained:own], request.Turns[:h.retained], request.Turns[own:])
	}
	return h
}

// replyDigest digests the history before the reply that turn belongs to; the
// turn count names the reply to this request. A reply is sealed before its own
// turns exist, and a source dialect can decode it into several consecutive
// assistant turns, so all of them share the digest of what precedes the first.
// The second return is the work, as ComputePrefixDigest reports it.
func (h *envelopeHistory) replyDigest(turn int) ([]byte, int, error) {
	if turn < h.retained {
		turn += h.instructions
	}
	turns := h.request.Turns
	if turn == len(turns) || turns[turn].Role == CanonicalAssistant {
		for turn > 0 && turns[turn-1].Role == CanonicalAssistant {
			turn--
		}
	}
	return ComputePrefixDigest(&h.request, turn)
}
