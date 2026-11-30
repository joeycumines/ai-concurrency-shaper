# Transcoding Live Experiments (Free-Tier Measurements)

This report records pre-registered, budget-bounded live endpoint experiments run through `internal/transcode/verification/liveprobe` and direct free-tier probes on `2026-11-30`. Every observation fixture under `internal/transcode/testcorpus/testdata/observations/` is redacted (status, error wording, structural facts, usage only; zero credentials or prompts).

## Evidence Layer

These results belong strictly to the **measured (live)** layer. They do not prove semantic equivalence and do not substitute for proven (Lean/Quint/Z3), validated (`preserve` / `-transcode-verify observe`), or sampled (covering-array / differential) checks.

## Pre-Registered Acceptance & Defect Probes

| Arm / Probe | Endpoint Class | Model | Outcome | 95% Wilson CI | Disposition / Finding |
| --- | --- | --- | --- | --- | --- |
| `messages -> chat` basic | OpenRouter `:free` (`/chat/completions`) | `nvidia/nemotron-3.5-lightning:free` | `2/2` HTTP 200 | `[0.342, 1.000]` | Accepted; response decodes cleanly through `DecodeChatResponseWithPolicy`. |
| `messages -> responses` multi-turn (`output_text`) | OpenRouter `:free` (`/responses`) | `nvidia/nemotron-3.5-lightning:free` | `2/2` HTTP 200 | `[0.342, 1.000]` | Accepted after assistant `output_text` fix. |
| `gemini -> messages` basic | OpenRouter `:free` (`/messages`) | `nvidia/nemotron-3.5-lightning:free` | `2/2` HTTP 200 | `[0.342, 1.000]` | Accepted; response decodes cleanly through `DecodeMessagesResponse`. |
| `messages -> gemini` basic | Genuine Gemini free tier | `gemini-3.5-flash-lite` | `2/2` HTTP 200 | `[0.342, 1.000]` | Accepted; `thoughtSignature` observed on tool-call turns. |
| Assistant `input_text` (pre-fix defect) | GitHub Copilot (`/responses`) | `gpt-6-luna` | `1/1` HTTP 400 | `[0.207, 1.000]` | Refused: `"Invalid value: 'input_text'. Supported values are: 'output_text' and 'refusal'."` (contradicts OpenAI OpenAPI). |
| Assistant `output_text` & `refusal` (post-fix) | GitHub Copilot (`/responses`) | `gpt-6-luna` | `2/2` HTTP 200 | `[0.342, 1.000]` | Accepted; confirms `RenderResponsesRequest` fix. |
| Mistral structural candidates (clean, `\u0000` NUL, long UUID `tool_call_id`, `role: developer`, mid-conversation `system`, array content + null assistant content) | NVIDIA loopback gateway (`/nvidia/v1/chat/completions`) | `mistral-large-4-1t-a52b-nvidia` | `6/6` HTTP 200 | `[0.610, 1.000]` | Falsified single-NUL, long `tool_call_id`, `developer`, and mid-system hypotheses; full 38KB-NUL review-turn payload remains open under session size limits. |

## Unmeasured / Quota-Limited Arms (Reported Honestly)

- **Gemini `pro` models**: Free-tier key returns HTTP 429 quota exhausted; **not measured** (no effectiveness claim made).
- **Multi-turn cached-input growth across 10+ repeats per arm on paid first-party OpenAI/Anthropic endpoints**: Free-tier-only policy excludes paid calls and scarce Copilot quota is preserved; **not measured** live beyond the recorded single-turn acceptance probes. Append-only prefix preservation is verified locally by `TestAppendOnlyRenderingResponsesWithPositionalSystem` and `TestGeminiMidSystemInlinePreservesAppendOnlyPrefix`.
- **Gemini Interactions live endpoint**: Free-tier key scope for `/v1beta/interactions` is not separately provisioned in `auth.json`; **not measured** live. Contract compliance is verified against the documented resource/stream schema in `internal/transcode/interactions_test.go`.

## Defaults Settled by Measurement

- **Mid-conversation system on Gemini / Chat without `system_anywhere`**: Defaults to `hoist` (preserving system authority), with explicit CLI opt-in `-transcode-mid-system-mode inline` for append-only prefix preservation under a named `mid_conversation_system` loss.
- **Assistant history on OpenAI Responses**: Always rendered as `output_text` / `refusal`, never `input_text`, directly driven by the `gpt-6-luna` 400/200 observation above.
- **Anthropic `2026-10-21` / Claude 4.7+ sampling parameters**: Stripped under `anthropic_controls` loss rather than forwarded, matching the 2026-10-21 migration contract.
