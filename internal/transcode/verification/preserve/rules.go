package preserve

import (
	"fmt"
	"slices"
	"strings"
)

// Kind categorizes a validation finding.
type Kind string

const (
	KindUnreportedChange Kind = "unreported_change"
	KindAvoidableLoss    Kind = "avoidable_loss"
	KindFalseConfession  Kind = "false_confession"
	KindInsensitiveLeaf  Kind = "insensitive_leaf"
	KindUnprovenLeaf     Kind = "unproven_leaf"
	KindOrderInsensitive Kind = "order_insensitive"
)

// Finding is a single preservation violation or privacy-safe divergence record.
type Finding struct {
	Rule   string
	Kind   Kind
	Path   string
	Detail string
}

// Fingerprint returns a privacy-safe key (no prompt content, no tool arguments,
// no credentials) suitable for deduplicated runtime observe logging.
func (f Finding) Fingerprint(stage string, src, dst Dialect) string {
	return fmt.Sprintf("%s|%s->%s|%s|%s|%s", stage, src, dst, f.Kind, f.Rule, f.Path)
}

func hasFeature(report []ReportEntry, features ...string) bool {
	for _, r := range report {
		if slices.Contains(features, r.Feature) {
			return true
		}
	}
	return false
}

// CheckRequest validates a source->target request conversion against the
// preservation rules and joins every finding with the converter's report.
func CheckRequest(srcDialect, dstDialect Dialect, srcJSON, dstJSON []byte, report []ReportEntry) ([]Finding, error) {
	src, err := ParseRequest(srcDialect, srcJSON)
	if err != nil {
		return nil, err
	}
	dst, err := ParseRequest(dstDialect, dstJSON)
	if err != nil {
		return nil, err
	}
	var findings []Finding

	// R01: tool_result is_error must survive or be reported as tool_result_error_status.
	for i, tr := range src.ToolResults {
		if !tr.IsError {
			continue
		}
		preserved := false
		for _, dtr := range dst.ToolResults {
			if (tr.CallID != "" && dtr.CallID == tr.CallID) || (tr.CallID == "" && i < len(dst.ToolResults)) {
				if dtr.IsError {
					preserved = true
				}
				break
			}
		}
		if !preserved {
			if dstDialect == DialectMessages {
				findings = append(findings, Finding{
					Rule:   "R01_DROPPED_IS_ERROR",
					Kind:   KindAvoidableLoss,
					Path:   fmt.Sprintf("tool_results[%d].is_error", i),
					Detail: "target messages dialect supports is_error natively",
				})
			} else if !hasFeature(report, "tool_result_error_status") {
				findings = append(findings, Finding{
					Rule:   "R01_DROPPED_IS_ERROR",
					Kind:   KindUnreportedChange,
					Path:   fmt.Sprintf("tool_results[%d].is_error", i),
					Detail: "tool result is_error flag disappeared without tool_result_error_status report",
				})
			}
		}
	}

	// R02: tool result call_id must survive when target carries call_ids.
	for i, tr := range src.ToolResults {
		if tr.CallID == "" {
			continue
		}
		found := false
		for _, dtr := range dst.ToolResults {
			if dtr.CallID == tr.CallID {
				found = true
				break
			}
		}
		if !found && !hasFeature(report, "gemini_call_id_synthesized") {
			findings = append(findings, Finding{
				Rule:   "R02_DROPPED_CALL_ID",
				Kind:   KindUnreportedChange,
				Path:   fmt.Sprintf("tool_results[%d].call_id", i),
				Detail: "tool result call_id missing in target",
			})
		}
	}

	// R03: forced or required tool_choice must not be silently weakened to auto/omitted.
	if (src.ToolChoice.Mode == "forced" || src.ToolChoice.Mode == "required") &&
		(dst.ToolChoice.Mode == "" || dst.ToolChoice.Mode == "auto") {
		findings = append(findings, Finding{
			Rule:   "R03_WEAKENED_TOOL_CHOICE",
			Kind:   KindUnreportedChange,
			Path:   "tool_choice",
			Detail: fmt.Sprintf("tool_choice weakened from %s to %q", src.ToolChoice.Mode, dst.ToolChoice.Mode),
		})
	}
	if src.ToolChoice.Mode == "forced" && dst.ToolChoice.Mode == "forced" && src.ToolChoice.Name != dst.ToolChoice.Name {
		findings = append(findings, Finding{
			Rule:   "R03_WEAKENED_TOOL_CHOICE",
			Kind:   KindUnreportedChange,
			Path:   "tool_choice.name",
			Detail: "forced tool name changed in target",
		})
	}

	// R04: tool declaration names and tool call names must survive.
	if len(src.ToolNames) > 0 && !containsAll(dst.ToolNames, src.ToolNames) &&
		!hasFeature(report, "anthropic_tool_changes", "namespace_tools", "server_side_tools") {
		findings = append(findings, Finding{
			Rule:   "R04_TOOL_NAME_MISMATCH",
			Kind:   KindUnreportedChange,
			Path:   "tools",
			Detail: "one or more declared tool names missing from target",
		})
	}
	if len(src.ToolCallNames) > 0 && len(dst.ToolCallNames) != len(src.ToolCallNames) &&
		!hasFeature(report, "namespace_replay_undeclared") {
		findings = append(findings, Finding{
			Rule:   "R04_TOOL_NAME_MISMATCH",
			Kind:   KindUnreportedChange,
			Path:   "tool_calls",
			Detail: "tool call count changed in target",
		})
	}

	// R05: stop_sequences must survive unless target is Responses (which has no stop field) and reported.
	if len(src.StopSequences) > 0 && !containsAll(dst.StopSequences, src.StopSequences) {
		if dstDialect != DialectResponses {
			findings = append(findings, Finding{
				Rule:   "R05_DROPPED_STOP_SEQUENCES",
				Kind:   KindAvoidableLoss,
				Path:   "stop_sequences",
				Detail: fmt.Sprintf("target %s supports stop sequences natively", dstDialect),
			})
		} else if !hasFeature(report, "stop_sequences") {
			findings = append(findings, Finding{
				Rule:   "R05_DROPPED_STOP_SEQUENCES",
				Kind:   KindUnreportedChange,
				Path:   "stop_sequences",
				Detail: "stop sequences dropped without stop_sequences loss entry",
			})
		}
	}

	// R06: max_tokens must never be raised above source's limit.
	if src.MaxTokens != nil && dst.MaxTokens != nil && *dst.MaxTokens > *src.MaxTokens {
		findings = append(findings, Finding{
			Rule:   "R06_RAISED_MAX_TOKENS",
			Kind:   KindUnreportedChange,
			Path:   "max_tokens",
			Detail: fmt.Sprintf("target raised max_tokens from %d to %d", *src.MaxTokens, *dst.MaxTokens),
		})
	}

	// R07: trailing user text must survive.
	if len(src.UserTexts) > 0 {
		last := src.UserTexts[len(src.UserTexts)-1]
		if len(dst.UserTexts) == 0 || !strings.Contains(strings.Join(dst.UserTexts, "\n"), last) {
			findings = append(findings, Finding{
				Rule:   "R07_DROPPED_TRAILING_USER_TEXT",
				Kind:   KindUnreportedChange,
				Path:   "messages[last]",
				Detail: "trailing user text missing from target",
			})
		}
	}

	// R08: system/developer text must not vanish silently.
	dstSystemAll := ""
	for _, st := range dst.SystemTurns {
		dstSystemAll += "\n" + st.Text
	}
	for i, st := range src.SystemTurns {
		if !strings.Contains(dstSystemAll, st.Text) {
			if !hasFeature(report, "mid_conversation_system", "multiple_system_turns", "system_non_text_content") {
				findings = append(findings, Finding{
					Rule:   "R08_SYSTEM_LOST_OR_DEMOTED",
					Kind:   KindUnreportedChange,
					Path:   fmt.Sprintf("system[%d]", i),
					Detail: "system/developer instruction missing from target system channel without loss report",
				})
			}
		}
	}

	// R09: thinking / redacted_thinking must not vanish without a report entry.
	if (src.HasThinking || src.HasRedacted) && !dst.HasThinking {
		if !hasFeature(report, "thinking_blocks", "redacted_thinking", "anthropic_thinking_blocks", "responses_reasoning_items", "request_reasoning", "gemini_thought_part") {
			findings = append(findings, Finding{
				Rule:   "R09_THINKING_DROPPED",
				Kind:   KindUnreportedChange,
				Path:   "thinking",
				Detail: "source thinking/reasoning artifact absent from target without report entry",
			})
		}
	}

	// R13: avoidable loss check on report entries.
	for _, r := range report {
		if r.Feature == "stop_sequences" && dstDialect != DialectResponses {
			findings = append(findings, Finding{
				Rule:   "R13_AVOIDABLE_LOSS",
				Kind:   KindAvoidableLoss,
				Path:   r.Path,
				Detail: "reported stop_sequences loss on target that supports stop sequences",
			})
		}
		if r.Feature == "stop_sequences" && len(src.StopSequences) == 0 {
			findings = append(findings, Finding{
				Rule:   "R14_FALSE_CONFESSION",
				Kind:   KindFalseConfession,
				Path:   r.Path,
				Detail: "reported stop_sequences loss when source had no stop sequences",
			})
		}
		if r.Feature == "tool_result_error_status" && dstDialect == DialectMessages {
			findings = append(findings, Finding{
				Rule:   "R13_AVOIDABLE_LOSS",
				Kind:   KindAvoidableLoss,
				Path:   r.Path,
				Detail: "reported tool_result_error_status loss on Messages target",
			})
		}
	}

	return findings, nil
}

// CheckResponse validates a source->target response conversion.
func CheckResponse(srcDialect, dstDialect Dialect, srcJSON, dstJSON []byte, report []ReportEntry) ([]Finding, error) {
	src, err := ParseResponse(srcDialect, srcJSON)
	if err != nil {
		return nil, err
	}
	dst, err := ParseResponse(dstDialect, dstJSON)
	if err != nil {
		return nil, err
	}
	var findings []Finding

	if src.FinishKind != dst.FinishKind && src.FinishKind != "other" {
		findings = append(findings, Finding{
			Rule:   "R11_FINISH_REASON_MISMATCH",
			Kind:   KindUnreportedChange,
			Path:   "finish_reason",
			Detail: fmt.Sprintf("finish kind changed from %s to %s", src.FinishKind, dst.FinishKind),
		})
	}
	if src.Text != "" && !strings.Contains(dst.Text, src.Text) {
		findings = append(findings, Finding{
			Rule:   "R12_RESPONSE_CONTENT_LOST",
			Kind:   KindUnreportedChange,
			Path:   "content.text",
			Detail: "response text missing from target",
		})
	}
	if len(src.ToolCallNames) != len(dst.ToolCallNames) {
		findings = append(findings, Finding{
			Rule:   "R12_RESPONSE_CONTENT_LOST",
			Kind:   KindUnreportedChange,
			Path:   "content.tool_calls",
			Detail: "response tool call count changed",
		})
	}
	if src.HasThinking && !dst.HasThinking &&
		!hasFeature(report, "provider_reasoning_text", "provider_reasoning_thinking", "responses_reasoning_items", "thinking_blocks") {
		findings = append(findings, Finding{
			Rule:   "R09_THINKING_DROPPED",
			Kind:   KindUnreportedChange,
			Path:   "response.thinking",
			Detail: "response thinking/reasoning dropped without report entry",
		})
	}
	return findings, nil
}
