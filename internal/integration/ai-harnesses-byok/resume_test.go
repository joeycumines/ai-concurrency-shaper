package integration

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

// byokResumeTarget runs two turns of one CLI; the second turn resumes the
// first session, so its upstream request must carry the first exchange.
type byokResumeTarget struct {
	name    string
	service string
	profile string
	command string
	// turns overrides the shared script when a target needs a specific
	// upstream reply shape (for example an omitted-display thinking block).
	turns []map[string]any
}

// The shared scripted answers all name the codeword, so whichever auxiliary
// request a CLI makes first, the assistant answer stored in history carries it.
var byokResumeTurns = []map[string]any{
	{"text": "The codeword is banana."},
	{"text": "The codeword is banana."},
	{"text": "The codeword is banana."},
	{"text": "The codeword is banana."},
	{"text": "The codeword is banana."},
	{"text": "The codeword is banana."},
}

var byokResumeTargets = []byokResumeTarget{
	{
		name:    "qwen-code",
		service: "qwen-code",
		profile: "chat-deepseek-kimi-strict",
		command: `OPENAI_BASE_URL=http://shaper:8080/qwen-code-chat/v1 OPENAI_API_KEY=test-key OPENAI_MODEL=model-qwen-code-chat qwen -p "Remember the codeword I will tell you" >/dev/null 2>&1; ` +
			`OPENAI_BASE_URL=http://shaper:8080/qwen-code-chat/v1 OPENAI_API_KEY=test-key OPENAI_MODEL=model-qwen-code-chat qwen -p --continue "What is the codeword?"`,
	},
	{
		name:    "droid",
		service: "droid",
		profile: "responses-openai-gpt62-strict",
		command: `first=$(droid exec --auto low --no-telemetry --no-cloud-sync -o json -m model-droid-responses "Remember the codeword I will tell you" 2>&1); ` +
			`id=$(printf '%s' "$first" | grep -o '"session_id":"[^"]*"' | head -1 | cut -d'"' -f4); ` +
			`droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-responses -s "$id" "What is the codeword?"`,
	},
	{
		name:    "droid/messages",
		service: "droid",
		profile: "anthropic-fable-strict",
		turns: []map[string]any{
			{"text": "The codeword is banana.", "thinking": map[string]any{"text": "hidden reasoning", "display": "omitted"}},
			{"text": "The codeword is banana."},
			{"text": "The codeword is banana."},
			{"text": "The codeword is banana."},
			{"text": "The codeword is banana."},
			{"text": "The codeword is banana."},
		},
		command: `first=$(droid exec --auto low --no-telemetry --no-cloud-sync -o json -m model-droid-messages "Remember the codeword I will tell you" 2>&1); ` +
			`id=$(printf '%s' "$first" | grep -o '"session_id":"[^"]*"' | head -1 | cut -d'"' -f4); ` +
			`droid exec --auto low --no-telemetry --no-cloud-sync -m model-droid-messages -s "$id" "What is the codeword?"`,
	},
	{
		name:    "continue-cli",
		service: "continue-cli",
		profile: "chat-deepseek-kimi-strict",
		command: `cn -p "Remember the codeword I will tell you" --config /home/agent/.continue/config.yaml >/dev/null 2>&1; ` +
			`cn -p --resume "What is the codeword?" --config /home/agent/.continue/config.yaml`,
	},
	{
		name:    "aider",
		service: "aider",
		profile: "chat-deepseek-kimi-strict",
		command: `rm -f notes.txt && touch notes.txt && ` +
			`OPENAI_API_BASE=http://shaper:8080/aider-chat/v1 OPENAI_API_KEY=test-key LITELLM_LOCAL_MODEL_COST_MAP=True aider notes.txt --model openai/model-aider-chat --message "Remember the codeword I will tell you" --no-check-update --analytics-disable --yes-always --no-auto-commits --no-show-model-warnings >/dev/null 2>&1; ` +
			`OPENAI_API_BASE=http://shaper:8080/aider-chat/v1 OPENAI_API_KEY=test-key LITELLM_LOCAL_MODEL_COST_MAP=True aider notes.txt --restore-chat-history --model openai/model-aider-chat --message "What is the codeword?" --no-check-update --analytics-disable --yes-always --no-auto-commits --no-show-model-warnings`,
	},
	{
		name:    "goose",
		service: "goose",
		profile: "responses-openai-gpt62-strict",
		command: `GOOSE_MODE=auto GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-responses ANTHROPIC_HOST=http://shaper:8080/goose-responses ANTHROPIC_API_KEY=test-key goose run -n byok-resume -t "Remember the codeword I will tell you" >/dev/null 2>&1; ` +
			`GOOSE_MODE=auto GOOSE_PROVIDER=anthropic GOOSE_MODEL=model-goose-responses ANTHROPIC_HOST=http://shaper:8080/goose-responses ANTHROPIC_API_KEY=test-key goose run --resume -n byok-resume -t "What is the codeword?"`,
	},
	{
		name:    "cline",
		service: "cline",
		profile: "gemini-gc-strict-v4",
		command: `first=$(timeout -k 5 20 cline --config /home/agent/.cline-gemini -P anthropic -m model-cline-gemini --auto-approve true --json "Remember the codeword I will tell you" 2>&1); ` +
			`id=$(printf '%s' "$first" | grep -o '"conversationId":"[^"]*"' | head -1 | cut -d'"' -f4); ` +
			`timeout -k 5 20 cline --config /home/agent/.cline-gemini --id "$id" --auto-approve true --json "What is the codeword?"`,
	},
}

// TestBYOKResume proves a second, resumed turn carries the first exchange: the
// request that asks the follow-up question also contains the codeword answer.
func TestBYOKResume(t *testing.T) {
	for _, target := range byokResumeTargets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			simReset(t)
			turns := target.turns
			if turns == nil {
				turns = byokResumeTurns
			}
			simScript(t, target.profile, turns)
			result := sshRun(t, target.service, `cd /workspace && `+target.command, 240*time.Second)
			checkByokPin(t, target.name+"/resume", result.ExitCode == 0,
				fmt.Sprintf("exit %d stdout %s stderr %s", result.ExitCode, truncate(result.Stdout, 300), truncate(result.Stderr, 400)))
			if !expectByok(target.name + "/resume").exitOK {
				// Pinned: this CLI cannot resume headlessly, so there is no
				// follow-up request to inspect.
				return
			}

			requests := simRequests(t, target.profile)
			var followUp []string
			for _, request := range requests {
				body, err := base64.StdEncoding.DecodeString(request.BodyBase64)
				if err != nil {
					t.Fatalf("decode recorded request body: %v", err)
				}
				if strings.Contains(string(body), "What is the codeword?") {
					followUp = append(followUp, string(body))
				}
			}
			if len(followUp) == 0 {
				t.Fatalf("no upstream request carried the follow-up question (%d requests)", len(requests))
			}
			if !strings.Contains(followUp[len(followUp)-1], "banana") {
				t.Errorf("the resumed request does not carry the first exchange's answer")
			}
		})
	}
}
