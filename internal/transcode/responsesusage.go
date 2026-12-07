package transcode

// renderResponsesUsage normalizes canonical accounting for a Responses
// envelope. A client-facing envelope requires every component; an internal
// stream composition preserves missing breakdowns for its final renderer to
// decide. Both use the same arithmetic and derive totals only after clamping.
func renderResponsesUsage(
	usage CanonicalUsage,
	policy LossPolicy,
	report *ConversionReport,
	clientEnvelope bool,
) (*ResponsesUsage, error) {
	if usage.Unknown() {
		if clientEnvelope {
			return nil, report.Note(FeatureUsageUnknown, "usage",
				"the source response provided no token usage; the Responses usage object is omitted (the target wire does not require it)")
		}
		return nil, nil
	}
	if clamp := clampCanonicalUsage(&usage); !clamp.empty() {
		if err := clamp.record(report, "usage"); err != nil {
			return nil, err
		}
	}
	total := usage.TotalTokens
	if !usage.TotalKnown {
		var saturation string
		total, saturation = derivedUsageTotal(usage.InputTokens, usage.OutputTokens)
		if saturation != "" {
			if err := report.Note(FeatureUsageTotalMismatch, "usage", saturation); err != nil {
				return nil, err
			}
		}
	}
	if clientEnvelope {
		for _, component := range []struct {
			feature Feature
			name    string
			known   bool
		}{
			{FeatureUsageCacheReadUnknown, "input_tokens_details.cached_tokens", usage.CacheReadKnown},
			{FeatureUsageReasoningUnknown, "output_tokens_details.reasoning_tokens", usage.ReasoningKnown},
			{FeatureUsageUnknown, "input_tokens or output_tokens", usage.InputKnown && usage.OutputKnown},
		} {
			if !component.known {
				if err := report.Lose(policy, component.feature, "usage",
					"the upstream response did not provide "+component.name+"; the required Responses usage cannot be reproduced"); err != nil {
					return nil, err
				}
			}
		}
	}
	out := &ResponsesUsage{
		InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, TotalTokens: total,
	}
	if usage.CacheReadKnown || clientEnvelope {
		out.InputTokensDetails = &UsageInputTokensDetails{CachedTokens: usage.CacheReadTokens}
	}
	if usage.ReasoningKnown || clientEnvelope {
		out.OutputTokensDetails = &UsageOutputTokensDetails{ReasoningTokens: usage.ReasoningTokens}
	}
	return out, nil
}
