# Fixture provenance

Every golden template under `fixtures/<profile>/` reproduces a published vendor
or serving-engine wire example (anonymized: model names, ids, token counts, and
prose are parameterized). No fixture was promoted from a live capture.

| Fixture | Modeled from |
| :--- | :--- |
| `anthropic-fable-strict/text.json` | Anthropic Messages API reference (`POST /v1/messages` response object) |
| `anthropic-cohort-warn/text.json` | Anthropic Messages API reference, plus the documented `input_transformations` extension |
| `anthropic-oss-unsigned/text.json` | Anthropic Messages API reference as served by open-source `/v1/messages` engines (vLLM, llama-server): unsigned thinking and provider extension fields |
| `responses-openai-gpt62-strict/text.json` | OpenAI Responses API reference (`response` object) |
| `responses-azure-stateless/text.json` | Azure OpenAI Responses API reference (stateless mode) |
| `responses-meta-include-required/text.json` | OpenAI Responses API reference with `include`-gated encrypted reasoning |
| `responses-openresponses-vllm/text.json` | Open Responses specification as served by vLLM (`OpenResponses-Version` header, raw reasoning content) |
| `gemini-gc-strict-v4/text.json` | Google Gemini API `models.generateContent` reference (`GenerateContentResponse`) |
| `gemini-interactions-cloud/text.json` | Google Interactions API reference (Gemini API cloud surface) |
| `gemini-interactions-developer/text.json` | Google Interactions API reference (AI Studio developer surface) |
| `chat-deepseek-kimi-strict/text.json` | DeepSeek API reference (`reasoning_content` chat completion) |
| `chat-vllm-modern/text.json` | vLLM OpenAI-compatible server (`reasoning` field) |
| `chat-llamacpp-quirks/text.json` | llama.cpp server (`timings` extension, reasoning-format modes) |
| `chat-gemini-openai-compat/text.json` | Gemini API OpenAI compatibility reference (`extra_content.google.thought_signature`) |
| `chat-openrouter-details/text.json` | OpenRouter API reference (`reasoning_details[]`) |
| `chat-strict-openai-groq/text.json` | OpenAI Chat Completions reference as enforced by Groq (no non-standard reasoning fields) |

Placeholders (`{{TEXT}}`, `{{MODEL}}`, `{{ID}}`, `{{*_TOKENS}}`) are substituted
with JSON-safe values at render time. SSE frames are composed from the same
modeled shapes as the JSON templates rather than stored as separate `.sse`
templates.
