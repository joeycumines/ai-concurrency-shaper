# Mandatory for ALL readers

**This file intentionally contains no directory layout, file listing, or code structure details.**
Providing structural information here makes agents lazy, as they stop exploring source files, i.e. they guess. Don't guess. Read the actual code. Every time.

**Code must never reference session-scoped artefacts** — blueprint task numbers, review-round ids, incident nicknames: cite the observed behaviour or a commit instead, because a session reference is meaningless to anyone without the same context.

**All configuration options must be defined as command line flags — notable exceptions include secrets — and environment variables, ESPECIALLY any environment variable parsed within business logic, are strictly banned.**

**Meta tests are banned unless explicitly requested:** never add a test whose subject is other tests, documentation, or the presence or absence of an artefact rather than the program's own behaviour.

**The proxy's scope is not limited to what an analysis finds convenient:** anything a client needs in order to work — including stateful harness behaviour such as agent/thread lifecycles, mailboxes, and profile routing — can only live here, so never rule work out as "out of scope".

**Tests verify correctness; they do not define the solution:** Tests exist to prove that implementation obeys product requirements, specifications, and architectural invariants — tests are never the specification itself. Never contort business logic, introduce artificial asymmetries, or reward-hack production code to keep a test green when that test asserts an accidental ordering artifact, an implementation bug, or behavior that contradicts project invariants. If an existing test contradicts documented contracts or design principles, treat the test as a hypothesis that failed verification: inform the operator or correct the test to verify the true invariant honestly.

### What earns a place here

A change merges when it makes the proxy better for an operator who knows nothing about how it was made. Hold every feature, flag, tool and document to all of these; a change that fails one is redesigned or deleted, however much work it took:

- **Identifiers are opaque.** The gateway maps arbitrary model names to arbitrary protocols, so a model id, provider name, hostname or version string is matched only against operator configuration. Behaviour that differs between upstreams is an explicit capability, mapping or policy the operator sets; the proxy never infers it from the spelling of a name.
- **The upstream owns its rules — compatibility rewrites earn their scope.** Forward what the target dialect can express and relay the upstream's own error; speculative guards against what some vendor might reject, or workarounds for a misconfigured route or dialect, stay out. A target-dialect contract adaptation or observed-failure compatibility rewrite (such as downgrading a non-OpenAI structured-output schema outside OpenAI's documented `strict:true` subset, or truncating enums over OpenAI's size limit) belongs inside the directional loss and capability model: scoped strictly to the target dialects that share the constraint, default-compatible out of the box, observable per exchange, and opt-out through a capability or strict policy — never imposed on unrelated dialects and never stripped out solely to satisfy a slogan.
- **Paths are the operator's.** Only a configured route is intercepted. An unmapped path (a health check, a token counter) passes through, because the upstream may serve it.
- **A direction is whole or absent.** A protocol, direction or flag ships when streaming and non-streaming both carry text, tool calls with their namespaces, reasoning, usage, every terminal status and errors, or name the loss. Model the wire from the vendor's schema or captured bytes. A stub that compiles and passes its own happy-path test is absent: leave it out of the flags and the docs.
- **Built on the shared machinery.** A converter uses the canonical IR, the wire types and the stream state machines. An internal composition stage's output (an intermediate Responses envelope, for one) is not a client response.
- **Byte-exact means spliced.** A path that promises to keep bytes edits spans of the original; decoding and re-encoding a document is a rewrite.
- **Knobs earn their flag.** Add one when an operator has a real choice to make, with both values correct (never a flag whose only effect is suppressing a log note, or a workaround for a misconfigured dialect); wire it through every path it names and document it in the same change.
- **The repository holds the product.** Session work stays in gitignored scratch: probes of live vendor endpoints, vendor- or account-specific harnesses, experiment reports, coverage ledgers, progress inventories. Production code never imports verification code. A test or proof must fail when production code is wrong; one that checks only itself, its own model's expected strings, or another checker is a meta test.
- **Tests name behaviour.** A test asserts what a caller can observe. Pinning source text, a marker method, an accessor or a declaration to reach a coverage or mutation count is not a test.
- **Claims match the code.** "Supported", "covered" and "proven" in a document describe what a reader can reproduce now. Only the operator makes a ruling; a decision an agent made is recorded as reasoning and stays open to revision. In `CHANGELOG.md`, every release section describes only the net user-facing changes since the previous tagged release on `main` (never chronicling never-released removed flags or internal review-fix rounds); when cutting a release PR, promote all net changes into that version section and leave `## [Unreleased]` empty.

This is a **stealth reverse proxy** with bounded concurrency and a TUI dashboard.

Ensure these characteristics:

- It sits in front of one or more upstream HTTP APIs (e.g. LLM providers).
- Certain request routes (method + path, e.g. `POST /v1/messages`) are "limited" — concurrency-bound and queued.
- By default, requests outside the limited set pass through freely — no introspection needed beyond route matching.
- The proxy is by default completely transparent to both request and response content. Transcoding must provide the strongest guarantees of request/response integrity, and is strictly opt-in, with allowances for compatibility.
- Blocking (synchronous) request semantics mean the client call blocks until the proxy can admit it — this avoids the client needing its own backoff/retry logic.
- The TUI (charm/bubbletea v2) visualizes concurrency, queue state, and live metrics.
- The binary is `go install`-able from `github.com/joeycumines/ai-concurrency-shaper`.

### Admission and breaker invariants

The product exists so an upstream never *observes* more concurrency than configured: providers detect excess concurrency on their side, with their own accounting lag, and respond with 429s or temporary bans. This admission core was hard to get right; every change to it must preserve:

- A limited request holds its route slot (and the global slot, when configured) from before anything reaches the upstream until the exchange ends. Both slots are released together, after any hold.
- Holds cover the provider's accounting lag: the release cooldown on every release, the cancel cooldown when a client leaves after an upstream attempt started, and after an upstream failure the breaker's phantom penalty (or `-failure-hold` with the breaker off). A failure the upstream already reported keeps its hold even if the client disconnects; only an ambiguous outcome (no upstream status, or a proxy-generated error) after a client abort is suppressed.
- Breaker state changes only through a request's single `Allow` and the resolution of that admission (`RecordSuccess`, `RecordFailure`, `CancelProbe`). The only read-only checks are `WouldAllow` and the queue-depth bound, so rejecting a request before admission (open circuit, queue depth) never changes breaker state or probe epochs. A request admitted by `Allow` whose slot wait then times out, or that is cancelled before reaching upstream, cancels its own probe: the epoch advances and no other probe is touched. Every admitted `HALF_OPEN` probe is resolved or cancelled on every path. A probe superseded after going stale stays live until it resolves or is cancelled, so its success can still close the breaker.
- Only definitive upstream outcomes feed the breaker. Local failures (conversion errors, proxy-generated responses, local panics, signer failures, downstream write failures) and client aborts are neither success nor failure.
- With `-queue-comments`, the `200` SSE commit happens only after breaker admission. After it, every failure is a failed close (a comment, or a dialect error event), and classification and the journal read the status the exchange actually observed after the commit, never the commit's own `200`. That `200` is still the status the client received, so status metrics count it.
- Blocking is the contract: a waiting request is turned away only by an explicit bound (`-queue-depth`, `-queue-timeout`) or an open breaker.

### Transcoding

The proxy supports optional HTTP request/response transcoding between the OpenAI Responses, OpenAI Chat Completions, Anthropic Messages, Gemini GenerateContent, and Gemini Interactions APIs.

Transcoding handlers are **route-scoped wrappers** around the existing proxy pipeline. `Proxy` owns a set of route mappings (`WithTranscodeMapping`); when a request arrives whose method+path matches a configured mapping (e.g. `POST /v1/responses` → upstream `/v1/chat/completions`), `Proxy.ServeHTTP` dispatches the request to the matching `TranscodeHandler` instead of the transparent path. Dispatch is method-scoped: non-POST methods on a mapped path pass through transparently. The handler:

1. reads and unmarshals the request body into the client schema,
2. decodes it into a canonical intermediate representation and renders the upstream schema directly (never through chained wire JSON),
3. rewrites the request URL path, recomputes `Content-Length`, strips and reapplies authentication per the target policy, and forwards through the proxy's existing engine,
4. converts the upstream response back to the client dialect — either as a single JSON document or as a translated `text/event-stream`.

**Non-transcoded routes remain transparent passthrough.** With no mapping configured there is no interception. Transcoding is a configurable feature, **off by default**, enabled only via CLI flags (`-transcode-route` and its presets).

Transcoding invariants:

- Default behavior must be highly compatible out of the box — as strict as possible while remaining so: fidelity-only knobs (parameters, roles) are opt-in capabilities whose absence is an observable policy-gated loss, never a hard error and never a silently rendered incompatibility.
- Compatibility nuance: whether to absorb an upstream defect or refuse the exchange is decided per case, by what the client can still be told truthfully — clamped arithmetic, totals that do not add up, absent or over-large breakdowns and provider-extension fields can be absorbed and noted because the client dialect can carry the corrected value honestly, while a defect that would mislead the client (a missing required field, a type-corrupt modeled field, malformed syntax, a self-contradictory union arm) can justify refusal; every correction is recorded as a note, so the decision is visible in the per-request log.
- Client-facing protocols are OpenAI Responses, Anthropic Messages, Gemini GenerateContent (v1beta generateContent and streamGenerateContent), and Gemini Interactions (v1beta interactions). Chat Completions is an upstream-only fallback.
- Supported directions are every client protocol to every other upstream protocol; a protocol to itself is native. Prefer Responses → Chat Completions for Responses clients, and Messages → Responses when its explicit loss policy is configured.
- Match mappings by HTTP method + path. Create-route mappings are POST-only.
- Decode source wire type → canonical IR → render target wire type. Never chain JSON conversions through another dialect.
- The supported surface is a strict subset. Every unsupported field or variant must produce a client-dialect error; never silently drop, default, merge, or reinterpret it.
- Preserve turn boundaries, content order, tool-call identity, tool-result identity, and stream lifecycle ordering.
- Thinking-block synthesis: the proxy may synthesize an Anthropic `thinking` block only under the `provider_reasoning_thinking` capability and only with the marker signature (`SyntheticThinkingSignature`), and removes every marker-signature block from replayed history before anything is sent, so the marker never reaches an upstream (operator ruling, 2026-09-07); native routes apply it too. `redacted_thinking` is never synthesized (no source data exists). Every other thinking block is a source-authenticated artifact: preserve it byte-for-byte or reject/explicitly lose it.
- Reasoning envelopes: with `-transcode-envelope-key`, an upstream's opaque reasoning travels through a client of another dialect in an authenticated envelope and returns to that upstream unaltered. An envelope is bound to its provider, upstream model and credential source, verified before it is opened, never sent to any upstream (native routes drop it), and plain base64 because Google's SDKs re-encode signatures. Foreign or keyless is the `authenticated_thinking` loss; unauthentic is a 400.
- The model tests check every mapping that validates, whole: a new protocol joins their clients and upstreams in the change that adds it.
- Interactions specifics: upstream requests are stateless (`store:false`, the whole conversation in `input`); unlike GenerateContent paths, its clients accept SSE comments; only the create request is a route.
- Use event-specific SSE types. Emit every required field, keep `event:` equal to JSON `type`, and emit exactly one success terminal or one error terminal.
- A failed, malformed, truncated, or cancelled exchange must never be reported as a successful model completion.
- Strip inbound authentication before applying target authentication. Never forward credentials across providers blindly or log/journal them.
- `stream.Proxy` is mandatory for streaming copy/cancellation. The handler must still seal downstream writes, close the upstream body, and classify the final outcome before returning.
- Keep accepted-request, retry-replay, decoded-request, successful-response, and error-body limits separate.
- Official SDKs may be used only in temporary manual conformance checks, not as committed dependencies.
- Multi-mapping dispatch on a client route (e.g. `POST /v1/messages` targeting both chat completions and responses) is strictly registration-order independent. Peer upstream targets (`chat` and `responses`) are evaluated symmetrically; while `chat` acts as the fallback dialect when no dialect is declared, it never preempts or blocks explicitly mapped models or profiles on peer targets. A profile claimant whose target model carries an explicit dialect decides the profile; the deciding claimants must agree on dialect, target model, and reasoning tier, and one target model (or raw model name) must not carry two explicit dialects. Otherwise the request is refused with the same message in every registration order. A claimant whose target model carries no explicit dialect is an identity fallback that never conflicts: it yields to a decision, and among fallbacks `chat` serves.
- A `-transcode-profile` follows its target model's dialect: if any mapping on the route resolves the profile's target model to an explicit upstream dialect, that dialect serves the profile regardless of mapping registration order. Profile claims are authoritative against raw model matches: a non-claiming target's raw model match on a profile name must never steal a profile dispatch or forward a profile name upstream.
- Gemini specifics: the **path model is authoritative** — `POST /v1beta/models/{model}:generateContent` and `:streamGenerateContent` are parsed by `transcode.MatchGeminiRequestPath` (colon-split last segment, `ValidCatalogIdent` model), never by the route matcher; the same route key serves both operations. Gemini paths never receive SSE queue comments (the Python SDK raises on comment lines). Client query parameters are never forwarded to a Gemini upstream (the API rejects unknown parameters); the stream operation requires `alt=sse`. Gemini field names must use the camelCase JSON spelling — a snake_case name is rejected with an error naming the camelCase spelling. Thought signatures are retained per provider in the signature store and restored on replay; the documented `skip_thought_signature_validator` placeholder on the current turn's first call is the approved `gemini_thought_signature_placeholder` loss. Native Gemini never rewrites `modelVersion` — native Gemini responses pass through byte-identical. `-limit` patterns have no `{model}` wildcard: use the suffix patterns `POST /generateContent` / `POST /streamGenerateContent` (in the default set) to bound Gemini paths; a template-shaped `-limit` matches nothing, and any explicit `-limit` drops the defaults.

### Contract-role strictness and the directional loss model

The transcoder touches wire contracts of two different **roles**, and each role dictates a different strictness posture. Confusing the two — applying the client contract's strictness to the upstream contract — is the root of recurring availability failures (provider-extension fields like `completion_cost` and `cache_cost` must never break a request).

**Role 1 — the client contract (authoritative, pinned).** OpenAI Responses, Anthropic Messages, Gemini GenerateContent, and Gemini Interactions, on both the request (client→proxy) and response (proxy→client) surfaces. Each wire shadow declares the authoritative SDK snapshot it was derived from. The client contract is the seat of the **lossless-transcoding invariant**: what the client sends must be honored losslessly, or observably lost under a named loss key, or rejected — never silently dropped, defaulted, merged, or reinterpreted. Therefore **client-request decode is STRICT** (`DisallowUnknownFields`). A field the client sends that is outside the pinned surface is a client-dialect error, because ignoring it would break that invariant.

**Role 2 — the upstream provider contract (subject to change, extensible).** Every protocol on the upstream surface. The upstream is a third-party provider that extends its wire freely and independently (LiteLLM adds `completion_cost`/`cache_cost`; OpenRouter adds `cost`/`native_finish_reason`; vLLM adds `prompt_logprobs`/`metrics`; DeepSeek adds `logprobs.reasoning_content`). This contract is **subject to change** and is not under the client's or the transcoder's control. Therefore **upstream-response decode is TOLERANT to unknown fields** (`wire.DecodeTolerant`) — an unknown field is skipped (discarded) and never forwarded; it must never fail the request. There is **no automatic capture or logging** of a newly observed spelling: it is discoverable only by proactively capturing real bytes from an authorized gateway (see the README field-capture section), then modeling it in the wire shadows, documenting the modeled extension in a comment on the field, and adding it to the field-capture corpus.

**Tolerance is scoped, not blanket.** The upstream *envelope* (and the nested choice/message/usage objects) is the subject-to-change surface. The **content-block unions** and the **client request** are authoritative and stay strict: a `text` content block carrying `image_url`, or an unknown content-block `type`, is still rejected. Tolerance is a per-surface policy, not a per-field guess. On the OpenAI Responses upstream the OUTPUT ITEMS (and the content parts within them) likewise stay strict — they are content-bearing unions like the content-block unions, so an unknown output-item or content-part type is still rejected. The following ALWAYS reject on every surface (tolerance never relaxes them): duplicate JSON keys, illegal nulls on modeled fields, trailing values, malformed syntax, missing-required semantic fields, contradictory-union arm violations, and a **type-corrupt MODELED field** (e.g. `total_tokens:"two"` — a type error is never silently skipped). In the chat **stream**, the non-streaming `message` arm is a STRUCTURAL rejection (the streaming surface carries only deltas; a chunk carrying a `message` arm is corrupt wire, not a provider extension) — it is modeled in the shadow and rejected, so its content can never be silently dropped.

**A native passthrough is not a conversion.** When a model is served on its own dialect (`-native-route` plus the `-model-table` `via` fact), the proxy rewrites only the model identifier, removes reasoning the proxy owns (synthesized thinking, sealed envelopes), and forwards the document otherwise byte-identically. There is no target dialect to render, so the whole dialect contract — which fields are known, which unions are valid — belongs to the upstream: the request is validated structurally only (the ALWAYS-reject set above still holds: duplicate JSON keys, trailing values, malformed syntax), and everything the conversion path would have to model or reject is forwarded instead. Non-POST methods on a natively served path pass through transparently, exactly as on a transcoded route. The owning upstream returns its dialect-correct error for anything it cannot serve.

**The directional loss model.** Loss is **directional** and **per-feature**; the canonical IR is the pivot. The granular loss registry is direction-scoped: request-side keys (`request_reasoning`, `multiple_system_turns`, `anthropic_controls`, `previous_response_id`) and response-side keys (`provider_reasoning_text`, `usage_unknown`, `response_service_tier`). The **same field can be inert in one direction and a rejection in the other** — e.g. `reasoning_content` is a response-side provider extension in Chat→Messages (capability-gated text or an approved loss) while a request-side reasoning control is the separate `request_reasoning` key. For each direction every feature is routed to exactly one of three outcomes:

1. **Lossless** — the feature maps 1:1 to the target dialect and is forwarded.
2. **Observable loss** — the feature is non-portable and approved for loss; it is dropped and the loss is **logged** (see "Loss observability" below).
3. **Rejection** — the feature is non-portable and not approved; the conversion fails with a client-dialect error.

This three-way split is what preserves lossless transcoding: nothing is ever silently dropped, defaulted, merged, or reinterpreted. The tolerance on the upstream response does not relax it, because the invariant governs the client contract, and the union-arm strictness still guards client-visible content.

**Approved losses vs Notes.** The `ConversionReport.Losses` slice holds BOTH approved losses (`Lose`, gated by the policy) and **Notes** (`Note`) — a Note is a *sanctioned encoding* recorded WITHOUT a policy decision (a capability-gated or loss-sanctioned mapping that invents or reinterprets content, e.g. `provider_reasoning_text` mapped to ordinary text). A Note is **not** a loss. Logging and the startup summary must distinguish them.

**Loss observability.** At **startup**, each transcode route logs one summary of its **loss profile**: the policy's `Allowed` set (with `LossKeyDescription`), or `none (strict)` for a strict route. Per **request**, each conversion stage logs ONE aggregated line: `request`-side (after request conversion) and `response`-side (after response conversion) — at most two per exchange. The line lists `feature at path` for approved losses, and `note: feature at path: <detail>` for Notes (so a Note's rationale is inline, since the startup summary covers only the Allowed set). Duplicate `feature at path` entries are deduped. The two-stage split is deliberate: request-side losses are logged before the upstream round-trip, so they remain observable even when the upstream/response fails.

Authoritative contracts:
https://platform.openai.com/docs/api-reference/responses
https://platform.openai.com/docs/api-reference/chat
https://platform.claude.com/docs/en/api/messages
https://platform.claude.com/docs/en/build-with-claude/streaming
https://ai.google.dev/api/generate-content
https://aistudio.google.com/api-reference/interactions-api

### Streaming lifecycle

All streaming request/response proxying inside `TranscodeHandler` uses `stream.Proxy(ctx, local, remote)` from `github.com/joeycumines/sesame/stream`. This is mandatory — do not substitute `io.Copy` or raw net pipes.

`stream.Proxy` is the mandated bidirectional copy and cancellation boundary. The converted HTTP request body has already been submitted by `RoundTrip`; `stream.Proxy`'s local EOF triggers the configured adapter soft-close; the handler owns downstream sealing and body closure. `stream.Proxy` returns as soon as its context is cancelled but does not close the remote side itself, so the handler cancels the upstream request context on `r.Context().Done()`, which releases the upstream connection.

The handler translates SSE incrementally: it parses upstream `data:` frames, converts each event through the direction-specific state machine, writes the translated frame, and flushes it. A held terminal event is released by the `[DONE]` sentinel or upstream EOF, after which the reader stops so the limiter slot and upstream connection are released even when the upstream keeps the connection open. Malformed frames are skipped only where the remaining stream can still produce a valid lifecycle; a stream that ends before a terminal condition emits a client-dialect error event rather than a silent clean EOF.

### Secrets in output

- TUI output is not captured anywhere and is visible only to the local operator during an interactive session. Do not redact secrets from TUI display — the journal and TUI may show raw credential headers and URLs.
- Logging must be explicit about what is logged: never log arbitrary HTTP headers, which may contain secrets. The TUI shows the log, but log output is also captured in non-interactive sessions, so every log line must be safe there.
