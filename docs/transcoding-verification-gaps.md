# Transcoding Verification Gaps

This inventory audits the current tests against `docs/transcoding-contract-matrix.md`. It is an inventory only; it does not change production code.

Status values: `covered` means a named test checks the behavior; `partial` means one path or state machine is checked but the invariant is not exercised across every direction; `uncovered` means no test was found; `seam` means the behavior exists in production but cannot be observed directly by a unit test without a new in-package verification seam.

## Direction coverage

| Direction | Existing tests | Status | Missing or next seam |
| --- | --- | --- | --- |
| Responses client → Chat upstream | `internal/transcode/chat_stream_lifecycle_test.go`, `chat_stream_repeated_terminal_test.go`, `chat_stream_strict_test.go`, `chat_stream_terminal_test.go`, `stream_converters_test.go`, `stream_bounds_test.go` | covered | The existing cases are concrete; add generated traces in the integration simulator so every legal block transition is covered, not only the recorded cases. |
| Responses client → Gemini upstream | `internal/transcode/geministreamupstream_test.go`, `gemini_stream_commit_test.go`, `internal/proxy/gemini_upstream_stream_test.go` | covered | Add generated traces with finish/usage before final content and with signatures across repeated calls. |
| Responses client → Messages upstream | `internal/transcode/responses_messages_test.go`, `internal/transcode/responsesmessagesstream.go`, `internal/config/transcode_gemini_test.go` | covered | Direct JSON and SSE conversion implemented and tested; add expanded generated traces in the integration simulator as follow-up. |
| Responses/Messages ↔ Gemini Interactions | `internal/transcode/interactions_test.go`, `internal/transcode/wire/geminiinteractions/types_test.go` | covered | Strict client decode, loss-gated rendering, and real lifecycle SSE streaming covered by unit/handler tests; live free-tier endpoint acceptance not measured (quota/provisioning). |
| Messages client → Responses upstream | `anthropic_lifecycle_test.go`, `anthropic_stream_test.go`, `stream_converters_test.go`, `stream_fsm_test.go` | covered | Add generated vectors for interleaved item/part/call phases and all terminal statuses. |
| Messages client → Chat upstream | `chat_stream_lifecycle_test.go`, `chat_stream_repeated_terminal_test.go`, `stream_converters_test.go`, `stream_call_rollback_test.go` | covered | Add generated traces that switch between text, tool, and refusal blocks, including zero-argument calls. |
| Messages client → Gemini upstream | `geministreamupstream_test.go` (`TestGeminiUpstreamStreamAnthropicComposition*`), `stream_adapter_latch_test.go`, `stream_call_rollback_test.go`, `stream_eof_errors_test.go` | covered | Add generated vectors for thinking signatures and max-token terminal mapping. |
| Gemini client → Chat upstream | `geministreamclient_test.go`, `gemini_stream_commit_test.go`, `stream_bounds_test.go` | covered | Add generated vectors for tool ordinal compaction and final usage. |
| Gemini client → Responses upstream | `geministreamclient_test.go`, `gemini_stream_commit_test.go` | covered | Add generated vectors with multiple output items and optional `[DONE]`. |
| Gemini client → Messages upstream | `messagesstreamupstream_test.go`, `geministreamclient_test.go`, `stream_adapter_latch_test.go` | covered | Add generated vectors for thought-signature reuse and refusal/status fidelity. |

## Shared boundary coverage

| Boundary | Existing tests | Status | Missing or next seam |
| --- | --- | --- | --- |
| Terminal release by `[DONE]` or valid EOF | `chat_stream_terminal_test.go`, `chat_stream_strict_test.go`, `geministreamupstream_test.go`, `stream_call_rollback_test.go` | covered | Generated simulator must include both release paths for each upstream that has one. |
| Deferred finish/usage before block close | `geministreamupstream_test.go` (`TestGeminiUpstreamStreamTextThenFinishThenUsage`, `TestGeminiUpstreamStreamTrailingUsageOnlyChunkIsAbsorbed`), `chat_stream_repeated_terminal_test.go`, `anthropic_stream_test.go`; `internal/transcode/verification/lifecycle.go` (`no_success_while_block_open`) | covered | The exhaustive lifecycle check now proves no successor emits a success terminal while a block is open (15,623 reachable states x 12 inputs). |
| Duplicate and post-terminal events | `anthropic_lifecycle_test.go` lifecycle error matrices, `chat_stream_repeated_terminal_test.go` repeated-terminal cases, `responses_stream_fsm.go` validation classes; `production_oracle_test.go` (`duplicate_terminal`, `reemit_terminal`) | covered | Mutation checks prove the detectors reject duplicated terminals. |
| Content order and turn boundaries | `production_oracle_test.go` (`sourceTextTokens`, `emittedTextTokens`, `sourceReasoningTokens`, `emittedReasoningTokens`, `checkContentOrder`, `checkReasoningOrder`, `reorder_text_delta` / `reorder_thinking_delta` mutants) | covered | Every `text` vector is checked for exact concatenated byte equality between source deltas and emitted client deltas. All 16 reasoning vectors are driven a second time with `ProviderReasoningThinking`; where the renderer preserves reasoning, exact concatenated reasoning tokens must match the source, and the order mutant catches a swap. Renderers that legitimately drop reasoning are covered by the named-loss gate. Refusal remains presence-only. |
| Tool-call identity and dense ordinals | `stream_converters_test.go` (`TestChatToResponsesBufferedToolStartUntilIdentity`, `TestChatToAnthropicCompositionInMemory`, `TestChatToResponsesToolCallIndexCollision`), `anthropic_lifecycle_test.go`, `geministreamupstream_test.go`; `production_oracle_test.go` (`sourceToolIDs`, `emittedToolIDs`, `checkToolIdentity`, `swap_tool_identity` mutant); `verification/lifecycle.go` (`tool_ordinals_dense`, `tool_ordinals_stable`) | covered | The simulator compares source and emitted call ids in first-occurrence order and the abstract model proves ordinals are dense and immutable once assigned. Uniqueness/count alone no longer stands in for identity. |
| Zero-argument tool arguments | `stream_converters_test.go` (`TestChatToResponsesEmptyToolArguments`), `chat_stream_lifecycle_test.go` (`TestChatStreamOutputItemAddedEmptyArguments`), `continuity_test.go`; `verification/lifecycle.go` (`zero_arg_tool_synthesis`, `drop_braces_block_end` / `drop_braces_switch_block` mutants) | covered | The abstract model now proves that every close of a zero-argument tool block — at finish (`block_end`) and at a content phase switch (`switch_block`) — emits the synthesized `{}`. The `switch_block` rule originally omitted it; the invariant and two mutants catch that asymmetry. Generated vectors also include zero-argument calls. |
| Signature preservation and marker-signature scrubbing | `geministreamupstream_test.go` (`TestGeminiUpstreamStreamFunctionCallStoresSignature`), `gemini_thinking_test.go`, `thinking_test.go`, `geminischema.go` tests; `multiturn_chain_test.go` (`TestComposedSignatureCaptureThenReplay`, `TestComposedSignatureMissSurfacesNamedLoss`) | partial | A composed capture→store→replay trace now proves the Gemini function-call signature survives one full two-turn chain, and a miss surfaces the named placeholder loss. Other replay paths (marker-signature scrub across a composed round trip, Anthropic source-authenticated artifacts crossing protocols) still have only unit-site coverage, so the row remains partial rather than claiming every path. |
| Usage arithmetic, clamp, and note gating | `usage_arithmetic_test.go`, `usage_clamp_e2e_test.go`, `chat_stream_repeated_terminal_test.go`, `anthropic_stream_test.go` | covered | Simulator must use the same known/unknown distinction rather than fabricating zeros. |
| Budget saturation and failed mutation | `stream_bounds_test.go`, `stream_maximal_part_test.go`, `stream_fsm_test.go`, `upstream_classification_test.go` | covered | Exhaustive model must charge budgets before state mutation and prove mutants fail. |
| Client abort classification | `streamoutcome_test.go`, `stream_delivery_test.go`, `committed_stream_test.go`, `internal/proxy/transcode_cancel_fuzz_test.go` in `internal/proxy` | covered | Simulator should assert terminal classification only, not replace real socket cancellation tests. |
| stream.Proxy boundary and sealing | `stream_run.go`, `stream_test.go`, `stream_delivery_test.go`, `stream_writer_test.go`, proxy stream tests | seam | The boundary is production behavior; the simulator must exercise converters behind the same frameConverter interface and leave the real `stream.Proxy` tests as the transport-level proof. |
| Strict upstream content unions | `contract_role_strictness_test.go`, `upstream_wire_test.go`, `unions_fuzz_test.go`, `chat_stream_strict_test.go`, `wire_decode_categories_test.go` | covered | No production change; preservation oracle must not weaken these boundaries. |
| Loss and note observability | `direction_scoped_observability_test.go`, `flowlog_test.go`, `stream_local_failure_log_test.go`, `loss_matrix_test.go` | covered | Simulator should assert that gated losses and notes appear on the conversion reports, not only in logs. |

## Priority order for formalization

1. Shared bracket/lifecycle model: the only place where a single bad transition can produce a success terminal while a block is open.
2. Preservation oracle: is_error, tool identity, signatures, and terminal reason are the highest-risk silent losses named by the research literature and AGENTS.md.
3. Integration simulator: generated traces through production converters, with `--integration` gating in `TestMain`.
4. Mutation checks: a proof tool that cannot fail on corruption is not a proof tool.

## Current proof status

Both layers are implemented and enforced. The abstract lifecycle model proves
ten invariants over 15,623 reachable states x 12 inputs, with twelve mutants and
a coverage check that fails if any property loses its mutant. The production
oracle proves sixteen invariants over 56 vectors, eight adversarial cases (seven
rejected, one normalized), and seventeen mutants. A chained composition oracle
adds 13 legal two-hop pairs x 4 feature families (52 subtests) with per-hop
checks and a comparison of the original source with the final hop, plus four
per-hop and seven effect-class mutants under --integration. One end-to-end loss
is known and named: a Messages hop opens with a zero `message_start` usage
(recorded as `usage_unknown`), and the following Messages-upstream hop takes its
input count from that frame, so the chain reports zero input tokens. Exact rejection reasons and mutant/detector pairs are recorded in
`docs/transcoding-proof-mutations.md`.

### Three-encoding soundness argument

The lifecycle abstraction is now checked by three independent encodings:

1. **Z3, symbolic and unbounded.** `lifecycle_guards.smt2` proves the 12-guard
   disjunction is total over every symbolic state and input, and that all 66
   guard pairs are disjoint. `lifecycle_invariants.smt2` proves the concrete
   state invariant (with strengthening lemmas S1-S5) inductive from the initial
   state in one step, with budget caps left as arbitrary positive parameters —
   so `within_budget` holds for the production constants as well as the small
   abstract ones. Two transition queries prove that argument registers count
   tool deltas and nothing else, and that any transition closing a zero-argument
   tool block emits the synthesized `{}` before its block end. All six queries
   return `unsat`, and the harness requires exactly those six.
2. **Quint/TLC, independently encoded exhaustive model checking.**
   `lifecycle.qnt` encodes the same machine with set-valued block registers and
   ghost output fields; TLC verifies 12 named invariants over 180,844 distinct
   reachable states. Runtime mutants of the spec must fail with their named
   invariant, so a broken detector cannot pass silently.
3. **Go, original encoding.** Exhaustive BFS over the same 10 invariants with
   12 mutants, plus the production oracle over real converters.

The encodings are *bound*, not merely run side by side: Quint model-based
testing emits ITF traces, from a pinned seed, whose initial state and every
transition are replayed against Go's `CorrectRelation` with exact successor
state, emitted-label set and closed-block equality (1,200 transitions, covering
every label), and corrupted variants of both external artifacts must fail
their named detectors. The external tools are auto-detected and skipped
visibly when absent, documented in the README, and installed in a separate CI
proof job that fails when one is missing; they never become Go dependencies.

A canonical IR round-trip analogue (`roundtrip_contract_test.go`) decodes a
Messages request, renders it to Messages/Responses/Gemini request dialects and
decodes back, comparing an explicitly declared protected set (model where the
dialect carries it, text sequence, tool names). Gemini's path-authoritative
model is excluded by contract; a continuity miss must return no retained turns.
This mirrors LLM-Rosetta's scoped `≡_s` rather than claiming general wire identity.

Official-client conformance is checked as **wire-shape conformance against
documented client consumption rules**, not as an SDK pass:
`official_client_wire_test.go` drives all 56 vectors through a local accumulator
model of the Responses, Messages and Gemini clients, which address items by
position and require tool arguments to be a JSON object, and sixteen mutants of
real traces verify those detectors in every dialect. No official
SDK is imported (`go.mod` is unchanged); manual SDK replay remains optional,
untracked scratch evidence only.

A local active-learning-style equivalence probe (`local_equivalence_probe_test.go`,
under --integration only) treats the repo's own Chat→Responses converter as a
System Under Learning, enumerates 1,296 generated four-operation sequences and
checks each trace that reaches a terminal against the model's emitted bracket and terminal properties.
It is explicitly local SUL probing, not vendor learning, and uses no AALpy or
other dependency.

**Honest obligations.** All three encodings are hand-written and cross-checked
by trace replay, sampling and mutation — none is extracted from another. The
abstraction-to-production binding remains empirical: the oracle's 56 vectors,
17 mutants and 8 adversarial cases exercise real converters but do not cover a
converter's full input space. Gemini-client vectors carry no emitted bracket
lifecycle and stay guarded by the FSM terminal gate plus an adversarial case;
request-side loss coverage is limited to the `is_error` gate mutant. The
reasoning-summary bracket pair is upstream-only and is bound by the terminal
gates and the `unclosed_thinking_block_at_success` case, not by emitted-frame
checks. These are stated here rather than claimed as proven.

The same validation-class-14 bracket rule is now enforced on every render
machine that consumes the shared Responses FSM. `gateTerminalEnvelope` covers
the Messages render (including an open thinking block); `terminalChunk` in
`geministreamclient.go` now rejects an open output item at both `completed` and
`incomplete` envelopes, using the shared `firstOpenItem` helper. The regression
suite is `reasoning_terminal_bracket_test.go` and
`gemini_terminal_bracket_test.go`, plus the
`unclosed_thinking_block_at_success` and `incomplete_with_open_item`
integration cases. An unterminated *reasoning summary* is deliberately NOT an
open-item defect: reasoning items auto-register as closed, and the render drops
the summary under a named loss; `TestGeminiUnterminatedReasoningIsObservable`
pins that ruling so a future over-tightening cannot reject legitimate streams.

The emitted bracket checker also treats a bracket frame with no usable
identity as a violation rather than silently skipping it; the
`drop_block_identity` mutant proves that detector is exercised. The
`response.reasoning_summary_part.added/done` pair is deliberately NOT checked
there: a survey of all 56 vectors found zero emitted instances — that pair is
an upstream Responses event, converted into client thinking blocks rather than
forwarded. Its source-side binding is the Messages terminal gate and the
`unclosed_thinking_block_at_success` adversarial case; an empirical check
confirmed the Gemini render accepts a dropped source `.done` as the documented
named loss, so asserting rejection there would contradict that ruling.

The bracket-balance invariant from the verified research is now bound to a
production defect: the Responses-to-Messages terminal gate previously omitted
its open-thinking-block dimension, so a reasoning item whose
`reasoning_summary_part.done` was cut off reached `message_stop` with an
unsigned thinking block. `gateTerminalEnvelope` in
`anthropicresponsesterminal.go` now checks `reasoningBlockIndex`; the regression
is covered by `reasoning_terminal_bracket_test.go` and by the
`unclosed_thinking_block_at_success` integration adversarial case. Official
provider docs confirm the real consequence is an HTTP 400 on later tool-use
replay, not an immediate SDK stream-assembly exception.

The terminal count in the simulator counts terminal *batches*, not terminal
frames. `convertingReader.Read` (stream_reader.go) calls `FinalizeEOF` in the
data+EOF path even after a `Convert` batch declared a terminal; the second
terminal batch carries no events, so the client sees exactly one terminal event.
Terminal uniqueness is therefore asserted on emitted event types
(`checkTraceInvariants`) rather than on batch count. This is intentional and
should not be "fixed" by suppressing the faithful `FinalizeEOF` call.

## Four-layer evidence summary (2026-11-30)

No single verification layer proves semantic equivalence across LLM dialects. Every claim in this repository is explicitly scoped to its evidence layer:

- **Proven (model):**
  - Go exhaustive BFS (`internal/transcode/verification/lifecycle.go`): 10 invariants, 12 mutants, 15,623 states × 12 inputs.
  - Quint/TLC (`lifecycle.qnt`): 12 invariants over 180,844 reachable states + 1,200 ITF replayed transitions.
  - Z3 (`lifecycle_guards.smt2`, `lifecycle_invariants.smt2`): 6 `unsat` queries proving totality, disjointness, and parametric inductive invariants.
  - Lean 4.36.0 (`internal/transcode/verification/lean`): 9 machine-checked theorems (`chunk_invariance`, `terminal_monotonic`, `no_success_after_error`, `run_no_success_after_error`, `no_success_while_block_open`, `complement_roundtrip`, `render_append_only`, `ledger_empty_when_lossless`, `ledger_completeness`), axiom-audited to `{propext, Quot.sound}` only (zero `sorryAx`, zero `native_decide`), compiled executable differentially checked via `gmake proof-lean`.
- **Validated (per exchange):**
  - Independent translation-validation oracle (`internal/transcode/verification/preserve`, zero `internal/transcode` or `testing` imports) with 13 preservation rules, avoidable-loss and false-confession report join, leaf observability, leaf provenance (`RenderedRequestConstants`), and sibling-order perturbation across all 8 directions.
  - Runtime opt-in `-transcode-verify observe` logs deduplicated privacy-safe fingerprints only, without altering bytes or delaying admission.
- **Sampled (differential & mutation):**
  - Compile-once schemata mutation engine (`internal/transcode/verification/mutate`): 1,232/1,232 hand-table mutants caught in ~3m; `-skip-slower` bound available for generated-mutant developer loops.
  - Constrained strength-4 covering array (65 cases, 475/475 valid tuples, 100% post-filter) and held-out fault scoring (10/10 recall, 0/5 false alarms, with 95% Wilson intervals).
  - Stream algebra tests (`stream_algebra_test.go`) verifying byte-boundary chunk invariance (1-byte, 2-byte, UTF-8, CRLF, escapes) and truncation safety across frame cuts.
  - Contract drift checker (`internal/transcode/verification/contractcheck`, `gmake proof-contract CONTRACT_DIR=...`) comparing operator-supplied snapshots against Go wire shadows and `adjudications.json`.
- **Measured (live, free-tier only):**
  - Budgeted free-tier `liveprobe` harness (`internal/transcode/verification/liveprobe`, `gmake live-probe`) with redacted observation fixtures committed under `internal/transcode/testcorpus/testdata/observations/` (Copilot `gpt-6-luna` assistant `input_text` 400 vs `output_text`/`refusal` 200 and `call_id` 64-char max; OpenRouter `:free` chat/responses/messages 200; Gemini `gemini-3.5-flash-lite` 200 with `thoughtSignature`; NVIDIA `mistral-large-4` chat observations).
- **Named open limits / blockers:**
  - Full unattended triage of all ~24k operator-generated mutants and symbol-level ledger derivation remains in progress (`-skip-slower` added for fast loops).
  - Full paired live behavioral A/B effectiveness experiments (Wilson intervals + Holm correction) are bounded by free-tier rate limits (NVIDIA returned 429 on 2026-11-30; Copilot quota is scarce).
  - Gemini Interactions wire shadow (`internal/transcode/wire/geminiinteractions`) and contract table are landed; full runtime handler routing for `/v1beta/interactions` (upstream and client) remains to be wired end-to-end.
  - Operator flowlog replay against real unredacted flowlogs awaits operator permission (redacted replay corpus runs in `field_replay_corpus_test.go`).
