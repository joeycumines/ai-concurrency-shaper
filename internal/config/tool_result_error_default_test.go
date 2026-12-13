package config

// Live compatibility failure (2026-09-07): Claude Code marks failed tool
// results with is_error:true routinely, and the CLI default policy rejected
// the whole request (tool_result_error_status was registered but not
// default-approved). The default profile now approves the key so the
// documented permissive encoding (the visible [tool_result_error] prefix)
// applies out of the box; the strict programmatic policy, -transcode-strict
// -defaults, and an explicit negation still reject.

import (
	"testing"

	"github.com/joeycumines/ai-concurrency-shaper/internal/transcode"
)

func TestDefaultPolicyApprovesToolResultErrorStatus(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if !policy.Allows(transcode.FeatureToolResultErrorStatus) {
		t.Fatal("the CLI default policy must approve tool_result_error_status (Claude Code is_error tool results)")
	}
}

func TestStrictDefaultsStillRejectToolResultErrorStatus(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-strict-defaults",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureToolResultErrorStatus) {
		t.Fatal("-transcode-strict-defaults must withdraw the tool_result_error_status approval")
	}
}

func TestNegationWithdrawsToolResultErrorStatusDefault(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-allow-loss", "!tool_result_error_status",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureToolResultErrorStatus) {
		t.Fatal("an explicit negation must withdraw the tool_result_error_status default")
	}
}

func TestDefaultPolicyApprovesRequestCitations(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if !policy.Allows(transcode.FeatureRequestCitations) {
		t.Fatal("the CLI default policy must approve request_citations for replayed conversation history")
	}
}

// Live compatibility failure: Claude Code sends the advisor server tool
// (advisor_20260301) on every request under its beta, so the CLI default
// policy refusing anthropic_server_tools broke ordinary Claude Code traffic
// with "transcode field tools[0] uses unsupported feature
// anthropic_server_tools". The default profile now approves the key (the
// tool drops observably, like builtin_tools); strict defaults and an
// explicit negation still refuse.
func TestDefaultPolicyApprovesAnthropicServerTools(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if !policy.Allows(transcode.FeatureAnthropicServerTools) {
		t.Fatal("the CLI default policy must approve anthropic_server_tools (Claude Code sends the advisor server tool automatically)")
	}
	// The response-side twin is deliberately NOT default-approved:
	// approving the advisor definition drop must not silently approve
	// losing server-executed response content.
	if policy.Allows(transcode.FeatureAnthropicServerToolOutput) {
		t.Fatal("the CLI default policy must NOT approve anthropic_server_tool_output (response-side server content stays strict until named)")
	}
}

func TestStrictDefaultsStillRejectAnthropicServerTools(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-strict-defaults",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureAnthropicServerTools) {
		t.Fatal("-transcode-strict-defaults must withdraw the anthropic_server_tools approval")
	}
}

func TestNegationWithdrawsAnthropicServerToolsDefault(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-allow-loss", "!anthropic_server_tools",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureAnthropicServerTools) {
		t.Fatal("an explicit negation must withdraw the anthropic_server_tools default")
	}
}

// Dialect-enforced structured-output schemas outside OpenAI's strict
// subset forward strict:true verbatim with a Note under every policy —
// the decision is not a loss, so the key is deliberately absent from
// the default approvals: neither the default policy, strict defaults,
// nor a negation changes the forwarding, and none of them may refuse.
func TestDefaultPolicyApprovesStructuredOutputStrictness(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureStructuredOutputStrictness) {
		t.Fatal("the CLI default policy must NOT approve structured_output_strictness (dialect-enforced strictness forwards verbatim with a Note, never a gated loss)")
	}
}

func TestStrictDefaultsStillRejectStructuredOutputStrictness(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-strict-defaults",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureStructuredOutputStrictness) {
		t.Fatal("-transcode-strict-defaults must withdraw the structured_output_strictness approval")
	}
}

func TestNegationWithdrawsStructuredOutputStrictnessDefault(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-allow-loss", "!structured_output_strictness",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureStructuredOutputStrictness) {
		t.Fatal("an explicit negation must withdraw the structured_output_strictness default")
	}
}

// Oversized tool-schema enums are truncated on Chat renders under this
// approval; the CLI default policy approves it for providers enforcing the
// OpenAI-side size limit, while strict defaults and negation refuse the
// truncation instead of silently narrowing the client's schema.
func TestDefaultPolicyApprovesToolSchemaEnumSize(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if !policy.Allows(transcode.FeatureToolSchemaEnumSize) {
		t.Fatal("the CLI default policy must approve tool_schema_enum_size (oversized enums truncate instead of failing at the upstream)")
	}
}

func TestStrictDefaultsStillRejectToolSchemaEnumSize(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-strict-defaults",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureToolSchemaEnumSize) {
		t.Fatal("-transcode-strict-defaults must withdraw the tool_schema_enum_size approval")
	}
}

func TestNegationWithdrawsToolSchemaEnumSizeDefault(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-allow-loss", "!tool_schema_enum_size",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureToolSchemaEnumSize) {
		t.Fatal("an explicit negation must withdraw the tool_schema_enum_size default")
	}
}

func TestStrictDefaultsStillRejectRequestCitations(t *testing.T) {
	cfg, err := Parse([]string{
		"-upstream", "https://api.openai.com",
		"-transcode-messages-chat",
		"-transcode-strict-defaults",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ResolveAndValidate(); err != nil {
		t.Fatal(err)
	}
	policy := cfg.Providers[0].TranscodeMappings()[0].Mapping.LossPolicy
	if policy.Allows(transcode.FeatureRequestCitations) {
		t.Fatal("-transcode-strict-defaults must withdraw the request_citations approval")
	}
}
