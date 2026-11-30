package transcode

import (
	"fmt"
	"sync"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/verification/preserve"
)

const maxObserveFingerprints = 4096

// observeValidator runs preserve checks in observe-only mode and logs each
// distinct privacy-safe fingerprint at most once. It never modifies bytes,
// delays admission, or logs prompts, tool arguments, headers, or credentials.
type observeValidator struct {
	mu   sync.Mutex
	seen map[string]struct{}
	logf func(format string, args ...any)
}

func newObserveValidator(logf func(format string, args ...any)) *observeValidator {
	return &observeValidator{
		seen: map[string]struct{}{},
		logf: logf,
	}
}

func clientDialectForPreserve(p ClientProtocol) preserve.Dialect {
	switch p {
	case ClientMessages:
		return preserve.DialectMessages
	case ClientResponses:
		return preserve.DialectResponses
	case ClientGemini:
		return preserve.DialectGemini
	default:
		return ""
	}
}

func upstreamDialectForPreserve(p UpstreamProtocol) preserve.Dialect {
	switch p {
	case UpstreamChatCompletions:
		return preserve.DialectChat
	case UpstreamResponses:
		return preserve.DialectResponses
	case UpstreamMessages:
		return preserve.DialectMessages
	case UpstreamGemini:
		return preserve.DialectGemini
	default:
		return ""
	}
}

func reportToPreserveEntries(r ConversionReport) []preserve.ReportEntry {
	if len(r.Losses) == 0 {
		return nil
	}
	out := make([]preserve.ReportEntry, 0, len(r.Losses))
	for _, l := range r.Losses {
		out = append(out, preserve.ReportEntry{
			Feature: string(l.Feature),
			Path:    l.Path,
			Note:    l.Kind == NoteRecord,
		})
	}
	return out
}

func (o *observeValidator) observeRequest(
	clientProto ClientProtocol,
	upstreamProto UpstreamProtocol,
	srcBody, dstBody []byte,
	report ConversionReport,
) {
	if o == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			o.logf("transcode verify observe: recovered internal panic: %v", r)
		}
	}()
	srcD := clientDialectForPreserve(clientProto)
	dstD := upstreamDialectForPreserve(upstreamProto)
	if srcD == "" || dstD == "" {
		return
	}
	findings, err := preserve.CheckRequest(srcD, dstD, srcBody, dstBody, reportToPreserveEntries(report))
	if err != nil {
		return
	}
	delta := len(dstBody) - len(srcBody)
	for _, f := range findings {
		fp := f.Fingerprint("request", srcD, dstD)
		if o.record(fp) {
			o.logf("transcode verify observe: fingerprint=%s len_delta=%d", fp, delta)
		}
	}
}

func (o *observeValidator) record(fp string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.seen[fp]; ok {
		return false
	}
	if len(o.seen) >= maxObserveFingerprints {
		return false
	}
	o.seen[fp] = struct{}{}
	return true
}

// formatEnvelopeScope constructs the non-secret scope binding for a reasoning
// envelope on this mapping.
func (m Mapping) envelopeScope(upstreamModel, kind string) EnvelopeScope {
	return EnvelopeScope{
		Provider:      string(m.UpstreamProtocol),
		UpstreamModel: upstreamModel,
		AccountDigest: m.AccountScopeDigest,
		Kind:          kind,
	}
}

// SealReasoning seals opaque upstream reasoning bytes when an EnvelopeCodec is
// configured on the mapping.
func (m Mapping) SealReasoning(upstreamModel, kind string, opaque []byte) (string, error) {
	if m.EnvelopeCodec == nil {
		return "", fmt.Errorf("reasoning envelope not configured")
	}
	return m.EnvelopeCodec.Seal(m.envelopeScope(upstreamModel, kind), opaque)
}

// OpenReasoning verifies and opens a replayed reasoning envelope against this
// mapping's configured codec and scope.
func (m Mapping) OpenReasoning(upstreamModel, kind, token string) ([]byte, error) {
	if m.EnvelopeCodec == nil {
		return nil, ErrInvalidEnvelope
	}
	return m.EnvelopeCodec.Open(token, m.envelopeScope(upstreamModel, kind))
}
