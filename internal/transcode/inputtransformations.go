package transcode

// Upstream input_transformations: the envelope extension by which a provider
// reports what it changed about replayed input. It is parsed tolerantly and
// surfaced as a metric and a response-side Note, so a proxy-caused removal
// can never hide behind a vendor-side one.

import (
	"encoding/json"
	"fmt"
)

// Transformation reason sets, closed per dialect.
var (
	messagesTransformationReasons  = map[string]bool{"prefix_binding_mismatch": true}
	responsesTransformationReasons = map[string]bool{
		"prefix_mismatch": true, "end_user_mismatch": true, "model_mismatch": true,
		"organization_mismatch": true, "turn_boundary": true,
	}
)

// Transformation dialects.
const (
	TransformationDialectMessages  = "messages"
	TransformationDialectResponses = "responses"
	TransformationDialectChat      = "chat"
)

// upstreamTransformationReasons extracts each entry's reason from the raw
// extension array. A missing, non-string, or unknown reason is "other", and an
// entirely unexpected shape counts as one unnamed transformation.
func upstreamTransformationReasons(raw json.RawMessage, dialect string) []string {
	if len(raw) == 0 {
		return nil
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return []string{"other"}
	}
	reasons := make([]string, 0, len(entries))
	for _, entry := range entries {
		var reason string
		_ = json.Unmarshal(entry["reason"], &reason)
		known := false
		switch dialect {
		case TransformationDialectMessages:
			known = messagesTransformationReasons[reason]
		case TransformationDialectResponses:
			known = responsesTransformationReasons[reason]
		}
		if reason == "" || !known {
			reason = "other"
		}
		reasons = append(reasons, reason)
	}
	return reasons
}

// noteUpstreamTransformations records each transformation as a metric and one
// structured response-side Note.
func noteUpstreamTransformations(
	context *ExchangeContext,
	report *ConversionReport,
	dialect, path string,
	raw json.RawMessage,
) error {
	for _, reason := range upstreamTransformationReasons(raw, dialect) {
		if context != nil && context.transformationObserved != nil {
			context.transformationObserved(dialect, reason)
		}
		if err := report.Note(
			FeatureAuthenticatedThinking,
			path,
			fmt.Sprintf("upstream_reasoning_transformation: %s %s", path, reason),
		); err != nil {
			return err
		}
	}
	return nil
}
