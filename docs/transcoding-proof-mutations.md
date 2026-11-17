# Transcoding proof mutation report

Two independent proof layers are checked in this repository. Both are test-only
and fail on a deliberately corrupted model; neither changes production behavior.

## 1. Abstract stream lifecycle (`internal/transcode/verification`)

`lifecycle.go` is a finite transducer over a 12-symbol alphabet and a register
vector that mirrors the production budget and tool-identity state. `lifecycle_test.go`
enumerates every reachable state and checks nine invariants: `totality`,
`determinism`, `closed_blocks_previously_opened`, `at_most_one_open_block`,
`no_success_while_block_open`, `at_most_one_terminal`, `tool_ordinals_dense`,
`tool_ordinals_stable`, and `within_budget`. Exhaustive BFS visits 17,183 reachable
states x 12 inputs.

`tool_ordinals_dense` proves that the ordinals assigned to opened tool blocks are
exactly `0..n-1` with no gap or collision. `tool_ordinals_stable` proves that no
transition rewrites an ordinal after its block opens. Both are new: the model had
the registers but no property over them, so a sparse-index or identity-rewrite
defect would previously have been invisible to the abstract proof.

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
| `exceed_budget` | `within_budget` | double-charges the event counter |

`TestMutantReportCoversProperties` fails if any property has no mutant, so the
proof cannot silently lose an invariant.

## 2. Production preservation oracle and simulator (`internal/transcode`)

`production_oracle_test.go` constructs converters through `NewTranscodeHandler`
and `newFrameConverter`, drives 8 directions x 7 feature families (56 vectors),
and adds 6 adversarial cases and 10 non-vacuous mutants. `--integration` is
registered in `TestMain`, default false, and has no effect on production code.
Each mutant deep-clones a trace whose unmutated check first passes; the mutated
trace must then emit the named detector. The mutant's `check` function *is* the
detector, so a detector that always passes makes its mutant evade and fails the
test — the checks are non-vacuous by construction.

Mutation checks and rejection reasons:

- `drop_close_block` -> `missing_terminal`: clears the terminal count.
- `emit_success_before_close` -> `duplicate_terminal`: appends a second success terminal hit.
- `shift_tool_ordinal` -> `sparse_tool_ordinal`: rewrites the emitted tool ordinal to a sparse value.
- `strip_is_error` -> `policy_refusal`: seeds a real permissive `ConversionReport` from `DecodeMessagesRequest` + `RenderChatRequest`, proves the clean report passes, deletes the `tool_result_error_status` entry, and requires the strict-policy refusal detector.
- `reorder_usage_before_final_delta` -> `usage_order`: corrupts the terminal usage object so the required total is absent.
- `lose_signature` -> `signature_lost`: removes emitted signature facts and the corresponding report entry from a real Gemini signature trace.
- `duplicate_terminal` -> `duplicate_terminal`: appends a second terminal event.
- `bypass_budget` -> `eof_truncation`: injects an EOF/budget error into the trace.
- `reorder_text_delta` -> `content_order`: swaps the first and last emitted
  `response.output_text.delta` payloads. Every frame stays individually valid
  and a terminal is still present, so only the ordered source-to-emitted text
  projection detects it.
- `swap_tool_identity` -> `tool_identity`: consistently rewrites one emitted
  call id (including nested identity fields). Uniqueness and count checks still
  pass; only comparison against the source tool id detects it.

The `content_order` and `tool_identity` checks derive their expected values from
the fixture frames themselves (`sourceTextTokens` / `sourceToolIDs`) and compare
them with the emitted client dialect (`emittedTextTokens` / `emittedToolIDs`),
both decoded with `UseNumber`. They are exact for the portable `text` and tool
feature families, which have no sanctioned loss on those paths.

Verified summary from `go test ./internal/transcode -v -args --integration`:

`integration: directions=8 [responses_chat,gemini_chat,gemini_responses,gemini_messages,messages_responses,responses_gemini,messages_gemini,messages_chat] vectors=56 invariants=12 [terminal_lifecycle,tool_identity,dense_tool_ordinals,zero_arg_braces,strict_canonical_json,real_report_gate,policy_refusal_gate,content_order,source_text_order,source_tool_identity,adversarial_corpus,mutation_detection] adversarial=6 mutants=10 clean=56 rejected=6 caught=10`

All ten unmutated seeds pass their checks and all ten mutants are detected by
their named rules.
