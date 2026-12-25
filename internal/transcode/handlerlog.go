package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/joeycumines/ai-concurrency-shaper/internal/auth"
)

// isContextCancellationError reports whether the error is cancellation-derived
// (context.Canceled or context.DeadlineExceeded, possibly wrapped). Client
// abort suppression applies only to such errors: an unrelated transport or
// body failure racing with a client cancellation must win as its true
// classification.
func isContextCancellationError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// nowUnix returns the current unix time in seconds as a float64: the
// Responses contract's created_at is float64, so the generated stream
// identity timestamps share the type end-to-end.
func nowUnix() float64 {
	return float64(time.Now().Unix())
}

// derefInt returns the value of v, or 0 when v is nil.
func derefInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// logConversionReport logs approved losses and notes for observability. It
// aggregates ALL entries of one conversion into a SINGLE line for the given
// stage (request/response), so a route whose defaults approve several losses
// does not flood the log/TUI with one line per loss. Each entry is classified:
// an approved loss (the policy allows it) is logged as `feature at path`,
// followed by `[cause: <classification>]` when the loss carries an actionable
// cause (for example an envelope miss); a Note (a sanctioned encoding recorded
// WITHOUT a policy decision, losses.go Note) is logged as `note: feature at
// path: <detail>`, because the startup summary only covers the policy's
// Allowed set. The header is `approved loss(es)` when every entry is an
// approved loss, else `loss(es)/note(s)`. Duplicate feature@path entries are
// deduped preserving first-seen order.
func (h *TranscodeHandler) logConversionReport(report ConversionReport, r *http.Request, stage string) {
	flowFromContext(r.Context()).addReport(stage, report)
	if len(report.Losses) == 0 {
		return
	}
	type reportEntryKey struct {
		feature Feature
		path    string
		cause   string
	}
	seen := make(map[reportEntryKey]struct{}, len(report.Losses))
	var entries []string
	anyNote := false
	for _, loss := range report.Losses {
		// Dedupe on the raw feature/path/cause identity (preserving distinct
		// causes at one path while keeping the feature@path dedup contract
		// across Loss/Note), then render sanitized fields: a path or Note
		// detail can carry client-influenced text, and one request must never
		// forge a second "transcode:" log line.
		rawKey := reportEntryKey{
			feature: loss.Feature,
			path:    loss.Path,
			cause:   loss.Cause,
		}
		if _, dup := seen[rawKey]; dup {
			continue
		}
		seen[rawKey] = struct{}{}
		key := fmt.Sprintf("%s at %s", logSafeText(string(loss.Feature)), logSafeText(loss.Path))
		if loss.Kind == LossRecord {
			entry := key
			if loss.Cause != "" {
				entry += fmt.Sprintf(" [cause: %s]", logSafeText(loss.Cause))
			}
			entries = append(entries, entry)
		} else {
			anyNote = true
			if loss.Detail != "" {
				entries = append(entries, fmt.Sprintf("note: %s: %s", key, logSafeText(loss.Detail)))
			} else {
				entries = append(entries, fmt.Sprintf("note: %s", key))
			}
		}
	}
	if len(entries) == 0 {
		return
	}
	if report.Dropped > 0 {
		entries = append(entries, fmt.Sprintf(
			"note: report_overflow: %d further entries dropped after the bound (the report-overflow bound)",
			report.Dropped,
		))
	}
	header := "approved loss(es)"
	if anyNote {
		header = "loss(es)/note(s)"
	}
	log.Printf(
		"transcode: %s %s: %s %s: %s",
		logSafeText(r.Method),
		logSafeText(r.URL.Path),
		stage,
		header,
		strings.Join(entries, ", "),
	)
}

// boundErrorMessage truncates a client-visible error message to the
// configured ErrorMessageBytes bound. It delegates to the shared
// BoundErrorMessage so the bound policy has exactly one home.
func (h *TranscodeHandler) boundErrorMessage(message string) string {
	return BoundErrorMessage(message, h.cfg.BodyLimits.ErrorMessageBytes)
}

// logSafeText makes text safe to place in ONE operator log line. Every byte
// a client can influence must be neutralized: error text routinely embeds raw
// client JSON (encoding/json puts the offending KEY into UnmarshalTypeError,
// and a decoded key may contain a newline), and the request target is bounded
// only by net/http's header limit. Without this, a single request could
// inject a newline and forge a fully-formed "transcode: ..." operator line -
// which the TUI log ring would then render as its own entry. Control
// characters are escaped rather than dropped so the evidence survives, and the
// result is length-bounded so one request cannot flood the log.
func logSafeText(s string) string {
	const maxLoggedField = 512
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x`)
			const hex = "0123456789abcdef"
			b.WriteByte(hex[(r>>4)&0xf])
			b.WriteByte(hex[r&0xf])
		default:
			b.WriteRune(r)
		}
		if b.Len() >= maxLoggedField {
			b.WriteString("…")
			return b.String()
		}
	}
	return b.String()
}

// logRequestError logs a failure with its detail: local construction and
// conversion failures are logged, sanitized, and reported neutrally (the
// conversion-failure path stays observable to the operator). The upstream
// funnel caller passes the bounded outcome reason, which for an HTTP or body
// error is the client-visible message.
func (h *TranscodeHandler) logRequestError(r *http.Request, err error) {
	log.Printf("transcode: %s %s: %v",
		logSafeText(r.Method), logSafeText(r.URL.Path), logSafeText(err.Error()))
}

// logSealFailures writes one line naming why the exchange could not seal some of
// its reasoning. The loss each dialect records says only that the reasoning did
// not reach the client.
func (h *TranscodeHandler) logSealFailures(r *http.Request, context *ExchangeContext) {
	if reasons := context.envelope.sealFailures; len(reasons) > 0 {
		h.logRequestError(r, fmt.Errorf("reasoning envelope not sealed: %s", strings.Join(reasons, ", ")))
	}
}

// logUpstreamFailure records exactly one bounded, sanitized line for an
// upstream-side failure of the exchange's FIRST outcome. The provenance labels
// the failure, the observed upstream status is included when there is one, and
// the detail is the bounded reason carried on the outcome. Transport errors are
// excluded: their site line already logs the URL-sanitized error. Local
// conversion errors keep their own site-specific lines, and a later outcome
// (the handler's default local-failure defer) is not the exchange's truth and
// is never logged again.
func (h *TranscodeHandler) logUpstreamFailure(r *http.Request, outcome Outcome) {
	if r == nil || !outcome.UpstreamError() || outcome.Provenance == ProvenanceUpstreamTransportError {
		return
	}
	if sink := OutcomeSinkFromContext(r.Context()); sink != nil {
		if _, recorded := sink.Load(); recorded {
			return
		}
	}
	detail := outcome.ErrorDetail
	if detail == "" {
		detail = "the upstream exchange failed"
	}
	status := ""
	if outcome.UpstreamStatus.Set {
		status = fmt.Sprintf(" %d:", outcome.UpstreamStatus.Value)
	}
	h.logRequestError(r, fmt.Errorf("[%s]%s %s", outcome.Provenance, status, detail))
}

// logStreamConversionError records the operator-visible reason a live
// translated stream failed locally: the client gets the dialect error event,
// but without this line the log shows nothing. A stream that ran out without
// a terminal has no converter error, only that fact.
func (h *TranscodeHandler) logStreamConversionError(r *http.Request, cause error) {
	detail := "the upstream stream ended before a terminal event and no local error event was written"
	if cause != nil && !errors.Is(cause, io.EOF) {
		detail = h.boundErrorMessage(cause.Error())
	}
	h.logRequestError(r, fmt.Errorf("[%s] convert stream response: %s", ProvenanceLocalResponseConversionError, detail))
}

// sanitizeUpstreamTransportError redacts credential-bearing URL query values
// from an upstream transport error before it is logged, with the same
// guarantees as the native path (auth.SanitizeURLError).
func sanitizeUpstreamTransportError(err error) error {
	return auth.SanitizeURLError(err)
}
