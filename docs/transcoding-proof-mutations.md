# Transcoding proof mutation report

Two independent proof layers are checked in this repository. Both are test-only
and fail on a deliberately corrupted model; neither changes production behavior.

## 1. Abstract stream lifecycle (`internal/transcode/verification`)

`lifecycle.go` is a finite transducer over a 12-symbol alphabet and a register
vector that mirrors the production budget and tool-identity state. `lifecycle_test.go`
enumerates every reachable state and checks ten invariants: `totality`,
`determinism`, `closed_blocks_previously_opened`, `at_most_one_open_block`,
`no_success_while_block_open`, `at_most_one_terminal`, `tool_ordinals_dense`,
`tool_ordinals_stable`, `zero_arg_tool_synthesis`, and `within_budget`.
Exhaustive BFS visits 15,623 reachable states x 12 inputs.

`tool_ordinals_dense` proves that the ordinals assigned to opened tool blocks are
exactly `0..n-1` with no gap or collision. `tool_ordinals_stable` proves that no
transition rewrites an ordinal after its block opens. Both were added when the
model had the registers but no property over them, so a sparse-index or
identity-rewrite defect would previously have been invisible to the abstract
proof.

`zero_arg_tool_synthesis` closes an unsoundness in the abstraction itself. The
`block_end` rule emitted the synthesized `{}` (`outToolDeltaEmpty`) when it
closed a tool block that received no argument bytes, but the `switch_block` rule
closed the same kind of block without it, and no property checked either path.
Production does not have that asymmetry: `chatResponsesStreamState.toolCallClosure`
(`chatstreamtools.go`) always materializes an empty argument accumulation as
`{}`, and `closePendingToolCalls` (`chatstreamdelta.go`) invokes that closure at
a content phase switch as well as at finish. The new invariant checks every
transition that closes a zero-argument tool block, so the corrected
`switch_block` rule now matches `block_end` and production.
`TestZeroArgToolClosePathsAreReachable` proves both close paths occur on reachable
states, so a mutant that drops the synthesis on either path is non-vacuous.

Mutants (each must be rejected by its named property):

| Mutant | Detector | Corruption |
| --- | --- | --- |
| `no_rules` | `totality` | removes every transition |
| `ambiguous_rules` | `determinism` | enables two successors for `start` |
| `close_unopened_block` | `closed_blocks_previously_opened` | closes bit 15 |
| `two_open_blocks` | `at_most_one_open_block` | marks a second block open |
| `success_while_open` | `no_success_while_block_open` | emits success with a block open |
| `reemit_terminal` | `at_most_one_terminal` | increments the terminal count after terminal |
| `sparse_tool_ordinal` | `tool_ordinals_dense` | assigns a gapped ordinal at tool-block open |
| `shift_tool_ordinal` | `tool_ordinals_stable` | increments a live tool ordinal on a later delta |
| `drop_braces_block_end` | `zero_arg_tool_synthesis` | drops the synthesized `{}` when `block_end` closes a zero-argument tool |
| `drop_braces_switch_block` | `zero_arg_tool_synthesis` | drops the synthesized `{}` when `switch_block` closes a zero-argument tool |
| `braces_after_block_end` | `zero_arg_tool_synthesis` | emits the synthesized `{}` after the block end |
| `exceed_budget` | `within_budget` | double-charges the event counter |

`TestMutantReportCoversProperties` fails if any property has no mutant, so the
proof cannot silently lose an invariant.

## 2. Production preservation oracle and simulator (`internal/transcode`)

`production_oracle_test.go` constructs converters through `NewTranscodeHandler`
and `newFrameConverter`, drives 8 directions x 7 feature families (56 vectors),
and adds 8 adversarial cases and 17 non-vacuous mutants. `--integration` is
registered in `TestMain`, default false, and has no effect on production code.
Each mutant deep-clones a trace whose unmutated check first passes; the mutated
trace must then emit the named detector. The mutant's `check` function *is* the
detector, so a detector that always passes makes its mutant evade and fails the
test — the checks are non-vacuous by construction.

Mutation checks and rejection reasons:

- `drop_close_block` -> `missing_terminal`: clears the terminal count.
- `emit_success_before_close` -> `bracket_open_at_terminal`: moves the success terminal in front of the last `output_item.done`.
- `shift_tool_ordinal` -> `sparse_tool_ordinal`: rewrites the emitted tool ordinal to a sparse value.
- `strip_is_error` -> `policy_refusal`: seeds a real permissive `ConversionReport` from `DecodeMessagesRequest` + `RenderChatRequest`, proves the clean report passes, deletes the `tool_result_error_status` entry, and requires the strict-policy refusal detector.
- `reorder_usage_before_final_delta` -> `usage_order`: moves the usage-bearing terminal in front of the last content delta.
- `corrupt_output_usage` -> `usage_arithmetic`: changes the emitted output token count.
- `lose_signature` -> `signature_lost`: removes emitted signature facts and the corresponding report entry from a real Anthropic-upstream, Gemini-client (`gemini_messages`) signature trace.
- `duplicate_terminal` -> `duplicate_terminal`: appends a second terminal hit.
- `bypass_budget` -> `eof_truncation`: injects an EOF/budget error into the trace.
- `reorder_text_delta` -> `content_order`: swaps the first and last emitted
  `response.output_text.delta` payloads. Every frame stays individually valid
  and a terminal is still present, so only the ordered source-to-emitted text
  projection detects it.
- `reorder_thinking_delta` -> `content_order`: swaps the two emitted
  `response.reasoning_summary_text.delta` payloads on a two-fragment reasoning
  fixture driven with `ProviderReasoningThinking`. Only the ordered
  source-to-emitted reasoning projection detects the swap; without the
  capability the renderer drops the reasoning and this check would be vacuous.
- `swap_tool_identity` -> `tool_identity`: consistently rewrites one emitted
  call id (including nested identity fields). Uniqueness and count checks still
  pass; only comparison against the source tool id detects it.
- `drop_content_block_stop` -> `bracket_open_at_terminal`: removes the
  `content_block_stop` from an emitted Anthropic trace. Every remaining frame
  is individually valid and a terminal is present, so only the emitted
  bracket-balance invariant detects the open block at the terminal — the exact
  property both real production defects violated.
- `drop_output_item_done` -> `bracket_open_at_terminal`: removes
  `response.output_item.done` from an emitted Responses trace, proving the
  bracket check covers the Responses item/part dialect and not just Anthropic
  content blocks.
- `drop_block_identity` -> `bracket_frame_without_identity`: deletes `index`
  from an emitted `content_block_start`. Brackets still balance, so a silent
  skip on missing identity would let this frame evade accounting entirely.
- `gemini_duplicate_terminal` -> `duplicate_terminal`: appends a second emitted
  Gemini terminal chunk (and its recorded terminal hit).
- `gemini_terminal_unobserved` -> `terminal_unobserved`: removes the emitted
  `finishReason` marker while the terminal batch remains.

`sparse_tool_ordinal` is legal but hostile source: production must renumber the
gapped tool index, so the case is counted as normalized and its emitted trace
must satisfy every invariant. `missing_zero_arg_braces` drops the closing brace
of a call's arguments, which the Gemini render must reject.

The adversarial corpus also includes `incomplete_with_open_item`: a
Responses-to-Gemini `response.incomplete` whose output item was never closed by
`output_item.done`. The FSM deliberately tolerates open items at an incomplete
envelope and relies on the render machine for validation class 14; the Gemini
render now rejects it rather than emitting a `finishReason` chunk that would
report a clean completion while discarding the open item.

`unclosed_thinking_block_at_success`:
a Responses-to-Messages reasoning trace whose `reasoning_summary_part.done`
is cut off. It is rejected by the production terminal gate with
"open thinking block" rather than emitting `message_stop` with an unsigned
thinking block. This is the integration regression for the bracket-balance
invariant applied to a real production defect (see the contract matrix and
`internal/transcode/reasoning_terminal_bracket_test.go`).

The emitted bracket-balance invariant binds the abstract
`no_success_while_block_open` property to production *output* on every bracket-bearing vector (33 of 56):
an emitted `content_block_start` must be paired by `content_block_stop` before
any non-error terminal (an upstream failure may cut an open block), a stop may not close an unopened block, and no block may open
after a terminal; the Responses dialect is checked the same way over
`output_item.added/done` and `content_part.added/done`. Gemini client chunks
carry no emitted bracket lifecycle, so that direction stays guarded by the FSM
terminal gate and its adversarial case. Terminal detection is dialect-aware:
`emittedTerminalLabel` also recognizes a non-empty `candidates[].finishReason` and a Gemini error frame,
so the single-terminal invariant is no longer vacuous on the 21 Gemini-client
vectors; `gemini_duplicate_terminal` and `gemini_terminal_unobserved` prove the
detector is exercised there. This closes the abstraction-to-production
soundness gap for the bracket-bearing dialects (33 of 56 vectors; the rest carry
no emitted bracket lifecycle) mechanically rather than relying only on the adversarial cases that first exposed the two real defects.

The `content_order` and `tool_identity` checks derive their expected values from
the fixture frames themselves (`sourceTextTokens` / `sourceToolIDs`) and compare
them with the emitted client dialect (`emittedTextTokens` / `emittedToolIDs`),
both decoded with `UseNumber`. They are exact for the portable `text` and tool
feature families, which have no sanctioned loss on those paths.

Verified summary from `go test ./internal/transcode -v -args --integration`:

`integration: directions=8 [responses_chat,gemini_chat,gemini_responses,gemini_messages,messages_responses,responses_gemini,messages_gemini,messages_chat] vectors=56 invariants=16 [terminal_lifecycle,tool_identity,dense_tool_ordinals,zero_arg_braces,strict_canonical_json,real_report_gate,policy_refusal_gate,content_order,source_text_order,source_tool_identity,emitted_bracket_balance,gemini_terminal_visibility,usage_order,usage_arithmetic,adversarial_corpus,mutation_detection] adversarial=8 mutants=17 clean=56 rejected=7 normalized=1 caught=17`

All seventeen unmutated seeds pass their checks and all seventeen mutants are detected
by their named rules.

## Production mutants

`internal/transcode/verification/mutate` mutates the production converters.
`mutations.json` is the hand-written table (`gmake proof-mutation`); operators
generate further mutants of the same packages (`gmake
proof-mutation-generated`).

- Every mutant is a whole copy of the function (or composite-literal variable)
  it changes, reached through a dispatcher in the original, so one test binary
  per package holds them all. A change that cannot be dispatched — a constant,
  or a function that recovers — is compiled on its own.
- The unmutated tests run first, one by one. A test that fails there fails the
  analysis. The same run records which mutated functions each test calls.
- A mutant runs only against the tests that call it, cheapest first. It is
  caught when one of them reports a failure or panics, the same tests in the
  same process then pass on the unmutated code, and the failure repeats. A row
  that names a detector is caught by that test only. A timeout, a build
  failure, an unreached function or a survivor fails the run; a survivor can be
  accepted only by a written argument bound to the digest of its exact body.
