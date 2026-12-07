package transcode

import (
	"fmt"
	"math"
	"strings"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode/wire/geminigeneratecontent"
)

// geminiTokenCounts describes the disjoint counters shared by GenerateContent
// and Interactions. Tool input is beside ordinary input, and reasoning is
// beside ordinary output. Normalize each source counter before adding them:
// a negative counter must not subtract real usage, and a sum must not wrap.
// Presence remains the caller's dialect-specific decision.
type geminiTokenCounts struct {
	input, toolInput, output, reasoning, cached, total *int64
}

func geminiUsageCounts(u *geminigeneratecontent.UsageMetadata) geminiTokenCounts {
	return geminiTokenCounts{
		input: u.PromptTokenCount, toolInput: u.ToolUsePromptTokenCount,
		output: u.CandidatesTokenCount, reasoning: u.ThoughtsTokenCount,
		cached: u.CachedContentTokenCount, total: u.TotalTokenCount,
	}
}

func (c geminiTokenCounts) canonical(p usagePresence) (CanonicalUsage, usageClamp) {
	negative := false
	value := func(n *int64) int64 {
		if n == nil {
			return 0
		}
		return clampNegative(*n, &negative)
	}
	input, toolInput := value(c.input), value(c.toolInput)
	output, reasoning := value(c.output), value(c.reasoning)
	var saturations []string
	sum := func(name string, a, b int64) int64 {
		if total, ok := checkedUsageSum(a, b); ok {
			return total
		}
		saturations = append(saturations, fmt.Sprintf(
			"the %s total (%d + %d) exceeds the representable range; it is saturated to %d",
			name, a, b, int64(math.MaxInt64),
		))
		return math.MaxInt64
	}
	out := CanonicalUsage{
		InputTokens: sum("input", input, toolInput), OutputTokens: sum("output", output, reasoning),
		CacheReadTokens: value(c.cached), ReasoningTokens: reasoning, TotalTokens: value(c.total),
		InputKnown: p.input, OutputKnown: p.output, CacheReadKnown: p.cacheRead,
		ReasoningKnown: p.reasoning, TotalKnown: p.total,
	}
	clamp := clampCanonicalUsage(&out)
	if negative {
		source := func(n *int64) string {
			if n == nil {
				return "absent"
			}
			return fmt.Sprint(*n)
		}
		clamp.negativeCounts = true
		clamp.negativeDetail = fmt.Sprintf(
			"the source usage reported negative counts (input %s, tool input %s, output %s, reasoning %s, cached %s, total %s); each negative count is clamped to zero before summing components",
			source(c.input), source(c.toolInput), source(c.output), source(c.reasoning), source(c.cached), source(c.total),
		)
	}
	if len(saturations) > 0 {
		if clamp.totalMismatch {
			saturations = append(saturations, clamp.totalDetail)
		}
		clamp.totalMismatch = true
		clamp.totalDetail = strings.Join(saturations, "; ")
	}
	return out, clamp
}
