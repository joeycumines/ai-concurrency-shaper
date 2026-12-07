package transcode

import (
	"fmt"
	"math"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire"
	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/anthropicmessages"
)

// validateMessagesUsagePresence checks required totals before the value-based
// Usage wire struct can make an omitted count look like a measured zero. A
// response or message_start requires both totals; message_delta requires only
// output_tokens. An absent usage object retains the existing unknown-usage
// policy. The caller has already validated the complete wire shape, including
// illegal nulls and types; this probe adds only the per-event presence rules.
//
// https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/usage.py
// https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/message_delta_usage.py
func validateMessagesUsagePresence(envelope []byte, path string, requireInput bool) error {
	var probe struct {
		Usage *struct {
			InputTokens  *int `json:"input_tokens"`
			OutputTokens *int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := wire.DecodeTolerant(envelope, &probe); err != nil {
		return err
	}
	if probe.Usage == nil {
		return nil
	}
	missing := ""
	if requireInput && probe.Usage.InputTokens == nil {
		missing = "input_tokens"
	} else if probe.Usage.OutputTokens == nil {
		missing = "output_tokens"
	}
	if missing != "" {
		return &wire.DecodeError{
			Kind:    wire.DecodeMissingRequired,
			Path:    path + "." + missing,
			Message: "anthropic usage is missing " + missing,
		}
	}
	return nil
}

// mergeMessagesUsage applies cumulative updates by presence, never by max or
// addition. A present zero is a correction; an absent value leaves the latest
// count intact, including one learned from an earlier message_delta.
func mergeMessagesUsage(usage *anthropicmessages.Usage, delta *anthropicmessages.MessageDeltaUsage) {
	if delta.InputTokens != nil {
		usage.InputTokens = *delta.InputTokens
	}
	if delta.CacheReadInputTokens != nil {
		usage.CacheReadInputTokens = *delta.CacheReadInputTokens
	}
	if delta.CacheCreationInputTokens != nil {
		usage.CacheCreationInputTokens = *delta.CacheCreationInputTokens
	}
	usage.OutputTokens = delta.OutputTokens
	if delta.OutputTokensDetails != nil {
		usage.OutputTokensDetails = delta.OutputTokensDetails
	}
}

// messagesUsage converts disjoint Messages input counts into canonical totals.
// Clamp the components before adding them: a negative cached count must not
// subtract real input, and an overflowing sum must not wrap into a small total.
// Both the batch response and the streaming terminal use this boundary.
func messagesUsage(usage *anthropicmessages.Usage, report *ConversionReport) (CanonicalUsage, error) {
	if usage == nil {
		return CanonicalUsage{}, nil
	}
	negative := false
	input := clampNegative(int64(usage.InputTokens), &negative)
	out := CanonicalUsage{
		CacheReadTokens:  clampNegative(int64(usage.CacheReadInputTokens), &negative),
		CacheWriteTokens: clampNegative(int64(usage.CacheCreationInputTokens), &negative),
		OutputTokens:     clampNegative(int64(usage.OutputTokens), &negative),
		InputKnown:       true, CacheReadKnown: true, CacheWriteKnown: true, OutputKnown: true,
	}
	if usage.OutputTokensDetails != nil {
		out.ReasoningTokens = clampNegative(int64(usage.OutputTokensDetails.ThinkingTokens), &negative)
		out.ReasoningKnown = true
	}
	if negative {
		reasoning := "absent"
		if usage.OutputTokensDetails != nil {
			reasoning = fmt.Sprint(usage.OutputTokensDetails.ThinkingTokens)
		}
		if err := report.Note(FeatureUsageNegativeCounts, "usage", fmt.Sprintf(
			"the source Messages usage reported negative counts (uncached input %d, cache-read %d, cache-creation %d, output %d, reasoning %s); each negative count is clamped to zero",
			usage.InputTokens, usage.CacheReadInputTokens, usage.CacheCreationInputTokens, usage.OutputTokens, reasoning,
		)); err != nil {
			return CanonicalUsage{}, err
		}
	}
	withRead, readOK := checkedUsageSum(input, out.CacheReadTokens)
	withWrite, writeOK := checkedUsageSum(withRead, out.CacheWriteTokens)
	out.InputTokens = withWrite
	if !readOK || !writeOK {
		out.InputTokens = math.MaxInt64
		if err := report.Note(FeatureUsageTotalMismatch, "usage", fmt.Sprintf(
			"the Messages input total (uncached %d + cache-read %d + cache-creation %d) exceeds the representable range; input is saturated to %d",
			input, out.CacheReadTokens, out.CacheWriteTokens, int64(math.MaxInt64),
		)); err != nil {
			return CanonicalUsage{}, err
		}
	}
	return out, nil
}
