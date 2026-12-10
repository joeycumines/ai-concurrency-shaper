package integration

import (
	"strings"
	"testing"
)

// scenario is one matrix scenario.
type scenario string

const (
	S1 scenario = "S1" // single-turn text
	S2 scenario = "S2" // 3-turn tool loop
	S3 scenario = "S3" // reasoning replay across 3 turns
	S4 scenario = "S4" // mid-stream client cancel
	S5 scenario = "S5" // post-queue-comments tampered-envelope refusal
	S6 scenario = "S6" // upstream 429/503 relay
	S7 scenario = "S7" // envelope hygiene (assertion, not an expectation)
)

// outcome is the pinned CURRENT behaviour of one cell.
type outcome struct {
	status     int  // expected HTTP status (200 for a successful exchange)
	errorEvent bool // for streams: expect a dialect SSE error event after a 200 commit
	note       string
}

// expectationKey identifies one pinned cell.
type expectationKey struct {
	scenario scenario
	cell     string
	profile  string
	stream   bool
}

func cellKey(cell matrixCell) string {
	return string(cell.client) + "->" + string(cell.upstream)
}

// expectationOverrides pins cells whose current behaviour differs from the
// scenario default. It is filled from observed runs and reviewed cell by cell;
// later milestones flip exactly the cells their product change fixes.
var expectationOverrides = map[expectationKey]outcome{}

// scenarioDefaults is each scenario's default expected outcome.
var scenarioDefaults = map[scenario]outcome{
	S1: {status: 200},
}

// expect resolves one cell's pinned outcome.
func expect(s scenario, cell matrixCell, profile string, stream bool) outcome {
	if o, ok := expectationOverrides[expectationKey{scenario: s, cell: cellKey(cell), profile: profile, stream: stream}]; ok {
		return o
	}
	if o, ok := expectationOverrides[expectationKey{scenario: s, cell: cellKey(cell), profile: profile}]; ok {
		return o
	}
	return scenarioDefaults[s]
}

// checkOutcome compares an observed result with its pinned outcome.
func checkOutcome(t *testing.T, want outcome, res httpResult, turn turnResult) {
	t.Helper()
	if res.Status != want.status {
		t.Errorf("outcome mismatch: got status %d (body %s), pinned %d%s",
			res.Status, truncate(res.Body, 1024), want.status, pinnedNote(want))
		return
	}
	if want.status != 200 {
		return
	}
	if want.errorEvent {
		if !strings.Contains(string(res.Body), "error") {
			t.Errorf("expected a dialect SSE error event, got %s", truncate(res.Body, 1024))
		}
		return
	}
	if turn.text == "" && len(turn.toolCalls) == 0 && len(turn.rawAssistant) == 0 {
		t.Errorf("successful exchange carried no assistant content: %s", truncate(res.Body, 1024))
	}
}

func pinnedNote(want outcome) string {
	if want.note == "" {
		return ""
	}
	return " (" + want.note + ")"
}
