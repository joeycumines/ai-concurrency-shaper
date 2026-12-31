package transcode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
)

// LossKind distinguishes an approved loss from a Note (a sanctioned encoding).
type LossKind uint8

const (
	// LossRecord is an approved loss (Lose): a feature dropped because the
	// policy allows it.
	LossRecord LossKind = iota
	// NoteRecord is a Note (Note): a sanctioned encoding recorded without a
	// policy decision; it is observable but is NOT a loss.
	NoteRecord
)

// ConversionLoss records a feature that was dropped under an approved loss
// policy (LossRecord) or a sanctioned encoding noted without a policy decision
// (NoteRecord).
type ConversionLoss struct {
	Feature Feature
	Path    string
	Detail  string
	// Cause is an optional actionable classification of an approved loss,
	// logged per request alongside feature at path (for example an
	// envelope-miss reason). It is distinct from Detail, which may carry the
	// full rationale for the flow record.
	Cause string
	Kind  LossKind
}

// ConversionReport accumulates approved losses for one conversion. When the
// entry bound saturates, recording stops and Dropped counts the dropped
// entries (the aggregated note carries the observable fact; the report-overflow bound).
type ConversionReport struct {
	Losses []ConversionLoss
	// Dropped counts entries discarded after the bound was reached. Zero
	// means every entry was recorded.
	Dropped int
	// overflowNoted records that the single aggregated report_overflow note
	// has been emitted.
	overflowNoted bool
}

// reserve enforces the shared report bound for both entry paths. A report
// overflow is an OBSERVABILITY saturation, never an exchange failure
// (the report-overflow bound, operator-observed 2026-09-08: a 1.25MB Claude Code
// agentic request replays hundreds of tool results per turn and exhausted
// the 4096-entry bound, 502-ing the session — the report exists to make
// losses observable, and failing the exchange for report growth inverts
// that purpose). On overflow the report stops recording and one aggregated
// note names the saturation; the Dropped count surfaces the scale.
func (r *ConversionReport) reserve() error {
	if len(r.Losses) < maxStreamConversionReportEntries {
		return nil
	}
	// Count the entry BEFORE the note is written: the note interpolates the
	// count, so a note written first would report the number of entries
	// dropped so far rather than the entry that just overflowed, which on the
	// first saturation is zero.
	r.Dropped++
	r.noteOverflow()
	return errEntryDropped
}

// overflowDetail spells the aggregated note's detail from a dropped count. It
// says "beyond the observable bound" rather than "past the N-entry bound"
// because the entries may have been dropped by an absorbed scratch report that
// saturated while this report never did: the fact the note states is that
// entries were dropped, which is true on both paths.
func overflowDetail(dropped int) string {
	return fmt.Sprintf(
		"conversion report dropped %d entry(ies) beyond the %d-entry observable bound; further entries are aggregated here (observability saturation, never an exchange failure)",
		dropped,
		maxStreamConversionReportEntries,
	)
}

// noteOverflow records the single aggregated report_overflow note, or refreshes
// its detail when one already exists. reserve, absorb and restore all go
// through it so the note has exactly one spelling, can never be emitted twice,
// and never states a count that a later drop has made stale.
func (r *ConversionReport) noteOverflow() {
	if r.overflowNoted {
		for i := range r.Losses {
			if r.Losses[i].Feature == FeatureReportOverflow {
				r.Losses[i].Detail = overflowDetail(r.Dropped)
				return
			}
		}
		// The note is no longer in the slice, so the flag described a state
		// the entries disagree with: record it again rather than lose it.
	}
	r.overflowNoted = true
	r.Losses = append(r.Losses, ConversionLoss{
		Feature: FeatureReportOverflow,
		Path:    "report",
		Detail:  overflowDetail(r.Dropped),
		Kind:    NoteRecord,
	})
}

// errEntryDropped is the internal sentinel reserve returns once the report
// has saturated: Lose and Note swallow it (the entry is intentionally not
// recorded; the aggregated note + Dropped carry the fact), so the exchange
// never fails on report growth.
var errEntryDropped = errors.New("conversion report entry dropped after the bound")

// Lose records a loss of the feature, or returns an UnsupportedFeatureError
// when the policy does not allow it. The report is bounded: see reserve.
func (r *ConversionReport) Lose(
	policy LossPolicy,
	feature Feature,
	path string,
	detail string,
) error {
	return r.lose(policy, feature, path, detail, "")
}

// loseWithCause is Lose with an actionable cause classification recorded for
// the per-request log and the flow record.
func (r *ConversionReport) loseWithCause(
	policy LossPolicy,
	feature Feature,
	path string,
	detail string,
	cause string,
) error {
	return r.lose(policy, feature, path, detail, cause)
}

func (r *ConversionReport) lose(
	policy LossPolicy,
	feature Feature,
	path string,
	detail string,
	cause string,
) error {
	if err := policy.refusal(feature, path); err != nil {
		return err
	}
	if err := r.reserve(); err != nil {
		if errors.Is(err, errEntryDropped) {
			return nil
		}
		return err
	}
	r.Losses = append(r.Losses, ConversionLoss{
		Feature: feature,
		Path:    path,
		Detail:  detail,
		Cause:   cause,
		Kind:    LossRecord,
	})
	return nil
}

// Note records a named encoding that the conversion applied without a policy
// decision — the encoding is sanctioned by a capability or an approved loss
// — so it is observable even though no loss occurred.
// The report is bounded exactly like Lose: see reserve.
func (r *ConversionReport) Note(feature Feature, path string, detail string) error {
	if err := r.reserve(); err != nil {
		if errors.Is(err, errEntryDropped) {
			return nil
		}
		return err
	}
	r.Losses = append(r.Losses, ConversionLoss{
		Feature: feature,
		Path:    path,
		Detail:  detail,
		Kind:    NoteRecord,
	})
	return nil
}

// absorb folds a scratch report into r through the SAME bounded path Lose and
// Note use, so a transactional sub-render can collect into its own report and
// commit on success without exceeding the entry bound.
//
// The scratch's own FeatureReportOverflow entry is a META-entry, not a feature
// record: it is skipped, because r synthesizes its own note at the point r
// saturates. Carrying the flag across instead would suppress that note (r would
// finish with dropped entries and no explanation) and would also count the
// meta-entry itself as a dropped feature record.
//
// The scratch's already-dropped count is carried as a COUNT, not replayed as
// entries: replaying it through reserve would silently lose it whenever r still
// had room, because reserve only counts an entry when the bound is reached. The
// overflow note is emitted through the same guard the other entry paths use, so
// the invariant "a report with Dropped > 0 says so, once" holds for the report
// as a whole; when r has NOT reached its bound the note is still correct,
// because it records that entries were dropped rather than claiming a saturation
// that did not happen.
func (r *ConversionReport) absorb(other ConversionReport) {
	for _, loss := range other.Losses {
		if loss.Feature == FeatureReportOverflow {
			continue
		}
		if err := r.reserve(); err != nil {
			// reserve has already recorded the overflow fact (the note once,
			// the Dropped count per entry); the entry itself is intentionally
			// not recorded, matching Lose and Note.
			continue
		}
		r.Losses = append(r.Losses, loss)
	}
	r.Dropped += other.Dropped
	if r.Dropped > 0 {
		r.noteOverflow()
	}
}

// reportMark is the observable prefix of a ConversionReport. A converter call
// takes one before it runs and restores it when the call fails, so no entry a
// failed call recorded stays in the report the handler logs.
type reportMark struct {
	losses        int
	dropped       int
	overflowNoted bool
}

// mark returns the report's observable prefix.
func (r *ConversionReport) mark() reportMark {
	return reportMark{losses: len(r.Losses), dropped: r.Dropped, overflowNoted: r.overflowNoted}
}

// restore discards every entry and count recorded after the mark. An overflow
// note that survives the mark keeps its PLACE but not its stale count: the
// refresh a later drop performed wrote into that entry, so the count is
// rewritten to the restored value here.
func (r *ConversionReport) restore(m reportMark) {
	r.Losses = r.Losses[:m.losses]
	r.Dropped = m.dropped
	r.overflowNoted = m.overflowNoted
	if r.overflowNoted {
		r.noteOverflow()
	}
}

// decodeJSONObject ensures function-call arguments are objects before
// converting them to Anthropic tool_use.input, whose final input must be an
// object. It delegates to the wire layer's shared strict object decoder so
// the object rule has exactly one implementation.
func decodeJSONObject(raw string) (map[string]json.RawMessage, error) {
	return wire.JSONObject(raw)
}

// trimJSONSpace returns data with surrounding whitespace removed.
func trimJSONSpace(data []byte) []byte {
	return bytes.TrimSpace(data)
}
