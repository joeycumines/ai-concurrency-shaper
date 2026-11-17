# Transcoding Verification Gaps

This inventory audits the current tests against `docs/transcoding-contract-matrix.md`. It is an inventory only; it does not change production code.

Status values: `covered` means a named test checks the behavior; `partial` means one path or state machine is checked but the invariant is not exercised across every direction; `uncovered` means no test was found; `seam` means the behavior exists in production but cannot be observed directly by a unit test without a new in-package verification seam.

## Direction coverage

| Direction | Existing tests | Status | Missing or next seam |
| --- | --- | --- | --- |
| Responses client → Chat upstream | `internal/transcode/chat_stream_lifecycle_test.go`, `chat_stream_repeated_terminal_test.go`, `chat_stream_strict_test.go`, `chat_stream_terminal_test.go`, `stream_converters_test.go`, `stream_bounds_test.go` | covered | The existing cases are concrete; add generated traces in the integration simulator so every legal block transition is covered, not only the recorded cases. |
| Responses client → Gemini upstream | `internal/transcode/geministreamupstream_test.go`, `gemini_stream_commit_test.go`, `internal/proxy/gemini_upstream_stream_test.go` | covered | Add generated traces with finish/usage before final content and with signatures across repeated calls. |
| Responses client → Messages upstream | No direct stream case in `internal/transcode/handlerstream.go`; Anthropic upstream state exercised by Gemini-client composition tests in `messagesstreamupstream_test.go` | uncovered | Do not invent a converter. The contract matrix records that `newFrameConverter` rejects this direction; the integration simulator bounds itself to the eight implemented directions, while the implemented Anthropic-upstream state is simulated through its Gemini-client composition. |
| Messages client → Responses upstream | `anthropic_lifecycle_test.go`, `anthropic_stream_test.go`, `stream_converters_test.go`, `stream_fsm_test.go` | covered | Add generated vectors for interleaved item/part/call phases and all terminal statuses. |
| Messages client → Chat upstream | `chat_stream_lifecycle_test.go`, `chat_stream_repeated_terminal_test.go`, `stream_converters_test.go`, `stream_call_rollback_test.go` | covered | Add generated traces that switch between text, tool, and refusal blocks, including zero-argument calls. |
| Messages client → Gemini upstream | `messagesstreamupstream_test.go`, `geministreamclient_test.go`, `stream_adapter_latch_test.go`, `stream_call_rollback_test.go` | covered | Add generated vectors for thinking signatures and max-token terminal mapping. |
| Gemini client → Chat upstream | `geministreamclient_test.go`, `gemini_stream_commit_test.go`, `stream_bounds_test.go` | covered | Add generated vectors for tool ordinal compaction and final usage. |
| Gemini client → Responses upstream | `geministreamclient_test.go`, `gemini_stream_commit_test.go` | covered | Add generated vectors with multiple output items and optional `[DONE]`. |
| Gemini client → Messages upstream | `geministreamupstream_test.go`, `messagesstreamupstream_test.go`, `stream_adapter_latch_test.go` | covered | Add generated vectors for thought-signature reuse and refusal/status fidelity. |

## Shared boundary coverage

| Boundary | Existing tests | Status | Missing or next seam |
| --- | --- | --- | --- |
| Terminal release by `[DONE]` or valid EOF | `chat_stream_terminal_test.go`, `chat_stream_strict_test.go`, `geministreamupstream_test.go`, `stream_call_rollback_test.go` | covered | Generated simulator must include both release paths for each upstream that has one. |
| Deferred finish/usage before block close | `geministreamupstream_test.go` (`TestGeminiUpstreamStreamTextThenFinishThenUsage`, `TestGeminiUpstreamStreamTrailingUsageOnlyChunkIsAbsorbed`), `chat_stream_repeated_terminal_test.go`, `anthropic_stream_test.go` | partial | No exhaustive check that no success terminal can be emitted while an abstract block remains open. The lifecycle model task supplies this proof. |
| Duplicate and post-terminal events | `anthropic_lifecycle_test.go` lifecycle error matrices, `chat_stream_repeated_terminal_test.go` repeated-terminal cases, `responses_stream_fsm.go` validation classes | covered | Add generated mutants in the mutation task. |
| Tool-call identity and dense ordinals | `stream_converters_test.go` (`TestChatToResponsesBufferedToolStartUntilIdentity`, `TestChatToAnthropicCompositionInMemory`, `TestChatToResponsesToolCallIndexCollision`), `anthropic_lifecycle_test.go`, `geministreamupstream_test.go` | covered | Simulator must assert dense ordinals on every generated parallel-tool trace. |
| Zero-argument tool arguments | `stream_converters_test.go` (`TestChatToResponsesEmptyToolArguments`), `chat_stream_lifecycle_test.go` (`TestChatStreamOutputItemAddedEmptyArguments`), `continuity_test.go` | covered | Include zero-argument calls in generated vectors. |
| Signature preservation and marker-signature scrubbing | `geministreamupstream_test.go` (`TestGeminiUpstreamStreamFunctionCallStoresSignature`), `gemini_thinking_test.go`, `thinking_test.go`, `geminischema.go` tests | partial | Unit tests cover individual sites; no generated multi-turn trace proves every replay path scrubs or restores signatures correctly. Preservation task supplies the oracle. |
| Usage arithmetic, clamp, and note gating | `usage_arithmetic_test.go`, `usage_clamp_e2e_test.go`, `chat_stream_repeated_terminal_test.go`, `anthropic_stream_test.go` | covered | Simulator must use the same known/unknown distinction rather than fabricating zeros. |
| Budget saturation and failed mutation | `stream_bounds_test.go`, `stream_maximal_part_test.go`, `stream_fsm_test.go`, `upstream_classification_test.go` | covered | Exhaustive model must charge budgets before state mutation and prove mutants fail. |
| Client abort classification | `streamoutcome_test.go`, `stream_delivery_test.go`, `committed_stream_test.go`, `internal/proxy/transcode_cancel_fuzz_test.go` in `internal/proxy` | covered | Simulator should assert terminal classification only, not replace real socket cancellation tests. |
| stream.Proxy boundary and sealing | `stream_run.go`, `stream_test.go`, `stream_delivery_test.go`, `stream_writer_test.go`, proxy stream tests | seam | The boundary is production behavior; the simulator must exercise converters behind the same frameConverter interface and leave the real `stream.Proxy` tests as the transport-level proof. |
| Strict upstream content unions | `contract_role_strictness_test.go`, `upstream_wire_test.go`, `unions_fuzz_test.go`, `chat_stream_strict_test.go`, `wire_decode_categories_test.go` | covered | No production change; preservation oracle must not weaken these boundaries. |
| Loss and note observability | `direction_scoped_observability_test.go`, `flowlog_test.go`, `stream_local_failure_log_test.go`, `loss_matrix_test.go` | covered | Simulator should assert that gated losses and notes appear on the conversion reports, not only in logs. |

## Priority order for formalization

1. Shared bracket/lifecycle model: the only place where a single bad transition can produce a success terminal while a block is open.
2. Preservation oracle: is_error, tool identity, signatures, and terminal reason are the highest-risk silent losses named by the research packet and GEMINI.md.
3. Integration simulator: generated traces through production converters, with `--integration` gating in `TestMain`.
4. Mutation checks: a proof tool that cannot fail on corruption is not a proof tool.
