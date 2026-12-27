package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// crossTarget is one CLI invocation against a non-native upstream.
type crossTarget struct {
	name     string
	service  string
	provider string
	profile  string
	command  string
	// turns overrides the shared one-turn script when a direction needs a
	// specific upstream reply shape (for example a continuation hop).
	turns []map[string]any
	// verify runs against the upstream requests the CLI produced, for
	// directions whose proof is about how those requests were made.
	verify func(*testing.T, []simRequest)
}

// crossTargets pins each CLI's cross-dialect directions: the client dialect is
// the CLI's own, the upstream is the profile's.
var crossTargets = []crossTarget{
	{
		name:     "claude-code_to_responses",
		service:  "claude-code",
		provider: "claude-code-responses",
		profile:  "responses-openai-gpt62-strict",
		command:  `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-responses claude -p "Say hello" --model model-claude-code-responses`,
	},
	{
		name:     "claude-code_to_chat",
		service:  "claude-code",
		provider: "claude-code-chat",
		profile:  "chat-deepseek-kimi-strict",
		command:  `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-chat claude -p "Say hello" --model model-claude-code-chat`,
	},
	{
		name:     "codex_to_gemini",
		service:  "codex",
		provider: "codex-gemini",
		profile:  "gemini-gc-strict-v4",
		command:  `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-gemini/v1" -m model-codex-gemini "Say hello"`,
	},
	{
		name:     "gemini-cli_to_chat",
		service:  "gemini-cli",
		provider: "gemini-cli-chat",
		profile:  "chat-deepseek-kimi-strict",
		command:  `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-chat GEMINI_API_KEY=test-key gemini -p "Say hello" -m model-gemini-cli-chat -y`,
	},
	{
		name:     "opencode_to_responses",
		service:  "opencode",
		provider: "opencode-responses",
		profile:  "responses-openai-gpt62-strict",
		command:  `opencode run --standalone --auto -m shaper-responses/model-opencode-responses "Say hello"`,
	},
	{
		name:     "opencode-v1_to_responses",
		service:  "opencode-v1",
		provider: "opencode-v1-responses",
		profile:  "responses-openai-gpt62-strict",
		command:  `opencode run -m shaper-responses/model-opencode-v1-responses "Say hello"`,
	},
	{
		name: "claude-code_to_gemini",
		// The Gemini upstream asks for one continuation hop, which the proxy
		// follows automatically inside the same exchange.
		turns: []map[string]any{
			{"text": "cross answer", "continuationHops": 1},
			{"text": "continuation answer"},
		},
		service:  "claude-code",
		provider: "claude-code-gemini",
		profile:  "gemini-gc-strict-v4",
		command:  `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-gemini claude -p "Say hello" --model model-claude-code-gemini`,
		verify:   verifyCredentialRotation,
	},
	{
		name:     "claude-code_to_interactions",
		service:  "claude-code",
		provider: "claude-code-interactions",
		profile:  "gemini-interactions-cloud",
		command:  `ANTHROPIC_BASE_URL=http://shaper:8080/claude-code-interactions claude -p "Say hello" --model model-claude-code-interactions`,
	},
	{
		name:     "codex_to_interactions",
		service:  "codex",
		provider: "codex-interactions",
		profile:  "gemini-interactions-cloud",
		command:  `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-interactions/v1" -m model-codex-interactions "Say hello"`,
	},
	{
		name:     "codex_to_chat",
		service:  "codex",
		provider: "codex-chat",
		profile:  "chat-deepseek-kimi-strict",
		command:  `OPENAI_API_KEY=test-key codex exec --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox -c model_providers.shaper.base_url="http://shaper:8080/codex-chat/v1" -m model-codex-chat "Say hello"`,
	},
	{
		name:     "gemini-cli_to_responses",
		service:  "gemini-cli",
		provider: "gemini-cli-responses",
		profile:  "responses-openai-gpt62-strict",
		command:  `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-responses GEMINI_API_KEY=test-key gemini -p "Say hello" -m model-gemini-cli-responses -y`,
	},
	{
		name:     "gemini-cli_to_interactions",
		service:  "gemini-cli",
		provider: "gemini-cli-interactions",
		profile:  "gemini-interactions-cloud",
		command:  `GOOGLE_GEMINI_BASE_URL=http://shaper:8080/gemini-cli-interactions GEMINI_API_KEY=test-key gemini -p "Say hello" -m model-gemini-cli-interactions -y`,
	},
	{
		name:     "opencode_to_chat",
		service:  "opencode",
		provider: "opencode-chat",
		profile:  "chat-deepseek-kimi-strict",
		command:  `opencode run --standalone --auto -m shaper-messages-chat/model-opencode-chat "Say hello"`,
	},
	{
		name:     "opencode_to_gemini",
		service:  "opencode",
		provider: "opencode-gemini",
		profile:  "gemini-gc-strict-v4",
		command:  `opencode run --standalone --auto -m shaper-messages-gemini/model-opencode-gemini "Say hello"`,
	},
	{
		name:     "opencode_responses_to_messages",
		service:  "opencode",
		provider: "opencode-messages",
		profile:  "anthropic-fable-strict",
		command:  `opencode run --standalone --auto -m shaper-openai-messages/model-opencode-messages "Say hello"`,
	},
	{
		name:     "opencode-v1_to_chat",
		service:  "opencode-v1",
		provider: "opencode-v1-chat",
		profile:  "chat-deepseek-kimi-strict",
		command:  `opencode run -m shaper-responses-chat/model-opencode-v1-chat "Say hello"`,
	},
	{
		name:     "copilot_messages_to_responses",
		service:  "copilot",
		provider: "copilot-responses",
		profile:  "responses-openai-gpt62-strict",
		command:  `COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-responses COPILOT_PROVIDER_API_KEY=test-key copilot -p "Say hello" --model model-copilot-responses --allow-all-tools`,
	},
	{
		name:     "copilot_messages_to_chat",
		service:  "copilot",
		provider: "copilot-chat",
		profile:  "chat-deepseek-kimi-strict",
		command:  `COPILOT_PROVIDER_TYPE=anthropic COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-chat COPILOT_PROVIDER_API_KEY=test-key copilot -p "Say hello" --model model-copilot-chat --allow-all-tools`,
	},
	{
		name:     "copilot_responses_to_messages",
		service:  "copilot",
		provider: "copilot-messages",
		profile:  "anthropic-fable-strict",
		command:  `COPILOT_PROVIDER_TYPE=openai COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-messages/v1 COPILOT_PROVIDER_API_KEY=test-key COPILOT_PROVIDER_WIRE_API=responses copilot -p "Say hello" --model model-copilot-messages --allow-all-tools`,
	},
	{
		name:     "copilot_responses_to_gemini",
		service:  "copilot",
		provider: "copilot-gemini",
		profile:  "gemini-gc-strict-v4",
		command:  `COPILOT_PROVIDER_TYPE=openai COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-gemini/v1 COPILOT_PROVIDER_API_KEY=test-key COPILOT_PROVIDER_WIRE_API=responses copilot -p "Say hello" --model model-copilot-gemini --allow-all-tools`,
	},
	{
		name:     "copilot_to_interactions",
		service:  "copilot",
		provider: "copilot-google",
		profile:  "gemini-interactions-cloud",
		command:  `COPILOT_PROVIDER_TYPE=google COPILOT_PROVIDER_BASE_URL=http://shaper:8080/copilot-google/v1beta COPILOT_PROVIDER_API_KEY=test-key copilot -p "Say hello" --model model-copilot-google --allow-all-tools`,
	},
}

// TestCLICrossDialects runs each cross direction and pins its outcome.
func TestCLICrossDialects(t *testing.T) {
	for _, target := range crossTargets {
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			turns := target.turns
			if turns == nil {
				turns = []map[string]any{{"text": "cross answer"}}
			}
			simScript(t, target.profile, turns)
			before := providerRequests(t, target.provider)
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)
			checkVendorPin(t, target.name, result)
			// Reaching the shaper is proven by its own request metric, which
			// counts local refusals too (an empty simulator log cannot tell a
			// CLI-side failure from a local refusal). Compare against the
			// pre-run baseline: the counters are cumulative across subtests.
			reached := providerRequests(t, target.provider) > before
			if !reached {
				t.Errorf("the CLI never reached the shaper provider %q", target.provider)
			}
			requests := simRequests(t, target.profile)
			if len(requests) == 0 {
				t.Errorf("the upstream recorded no request for %q", target.profile)
			}
			for i, request := range requests {
				if request.Verdict != "accepted" {
					t.Errorf("upstream request %d was rejected (%s): %s", i+1, request.Rejection, truncate(string(request.body(t)), 800))
				}
			}
			if target.verify != nil {
				target.verify(t, requests)
			}
		})
	}
}

// verifyCredentialRotation proves the auto-continue hops were authenticated
// separately: the rotating exec: helper issued a distinct credential per hop.
func verifyCredentialRotation(t *testing.T, requests []simRequest) {
	t.Helper()
	keys := map[string]struct{}{}
	for _, request := range requests {
		if key := request.Headers["X-Goog-Api-Key"]; key != "" {
			keys[key] = struct{}{}
		}
	}
	if len(keys) < 2 {
		t.Fatalf("hop credentials = %v, want two distinct exec: values", keys)
	}
	for key := range keys {
		if !strings.HasPrefix(key, "rotating-key-") {
			t.Fatalf("unexpected hop credential %q", key)
		}
	}
}

// providerRequests sums the shaper's request counter for a provider.
func providerRequests(t *testing.T, provider string) float64 {
	t.Helper()
	var total float64
	for _, sample := range scrape(t, "shaper_requests_total") {
		if sample.Labels["provider"] != provider {
			continue
		}
		var value float64
		if _, err := fmt.Sscanf(sample.Value, "%g", &value); err != nil {
			t.Fatalf("unparsable shaper_requests_total sample %q: %v", sample.Value, err)
		}
		total += value
	}
	return total
}
