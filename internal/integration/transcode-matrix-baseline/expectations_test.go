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
	status     int  // expected HTTP status
	errorEvent bool // the client stream carried a dialect error terminal
	noCarrier  bool // the carrier turn delivered no re-embeddable reasoning carrier
	// carrierStatus pins a failed carrier turn (S5's first request).
	carrierStatus int
	// identityLost pins that the tool call/result identity was lost on the
	// upstream replay (S2).
	identityLost bool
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
var scenarioDefaults = map[scenario]func(stream bool) outcome{
	S1: func(bool) outcome { return outcome{status: 200} },
	S2: func(bool) outcome { return outcome{status: 200} },
	S3: func(bool) outcome { return outcome{status: 200} },
	S4: func(bool) outcome { return outcome{status: 200} },
	S5: func(stream bool) outcome {
		if stream {
			return outcome{status: 200, errorEvent: true}
		}
		return outcome{status: 400}
	},
	S6: func(bool) outcome { return outcome{} },
}

// expect resolves one cell's pinned outcome.
func expect(s scenario, cell matrixCell, profile string, stream bool) outcome {
	if o, ok := expectationOverrides[expectationKey{scenario: s, cell: cellKey(cell), profile: profile, stream: stream}]; ok {
		return o
	}
	if o, ok := expectationOverrides[expectationKey{scenario: s, cell: cellKey(cell), profile: profile}]; ok {
		return o
	}
	return scenarioDefaults[s](stream)
}

// checkOutcome compares an observed result with its pinned outcome and
// reports mismatches in a copy-pasteable PIN form. identity, when non-nil,
// is the S2 tool-identity survival result.
func checkOutcome(t *testing.T, key expectationKey, want outcome, res httpResult, _ turnResult, consumeErr error, identity ...bool) {
	t.Helper()
	errorEvent := consumeErr != nil
	if res.Status == 200 && !errorEvent {
		errorEvent = streamHasErrorEvent(dialectOfCell(key.cell), res.Body)
	}
	identityLost := false
	if len(identity) > 0 {
		identityLost = !identity[0]
	}
	if res.Status != want.status || errorEvent != want.errorEvent || identityLost != want.identityLost {
		t.Errorf("PIN %s %s %s %s status=%d errorEvent=%v identityLost=%v (pinned status=%d errorEvent=%v identityLost=%v; body %s; err %v)",
			key.scenario, key.cell, key.profile, streamName(key.stream),
			res.Status, errorEvent, identityLost, want.status, want.errorEvent, want.identityLost,
			truncate(res.Body, 600), consumeErr)
	}
}

// dialectOfCell recovers the client dialect from a cell key.
func dialectOfCell(cell string) clientDialect {
	if i := strings.Index(cell, "->"); i > 0 {
		return clientDialect(cell[:i])
	}
	return ""
}
