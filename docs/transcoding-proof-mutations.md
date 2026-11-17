# Transcoding proof mutation report

This report records the deterministic mutation checks in `internal/transcode/production_oracle_test.go`. The same file implements the production preservation oracle and the `--integration` simulator.

The simulator is gated by `--integration`, registered in `TestMain`, default false, and has no effect on production code. With the flag enabled it constructs converters through `NewTranscodeHandler` and `h.newFrameConverter`, runs 8 directions x 7 feature families (56 vectors), 6 adversarial cases, and 8 non-vacuous mutants. Each mutant starts from a deep-cloned trace whose unmutated check passes; the mutated trace must then emit the named detector.

Mutation checks and rejection reasons:

- `drop_close_block` -> `missing_terminal`: clears the terminal count.
- `emit_success_before_close` -> `duplicate_terminal`: appends a second success terminal hit.
- `shift_tool_ordinal` -> `sparse_tool_ordinal`: rewrites the emitted tool ordinal to a sparse value.
- `strip_is_error` -> `policy_refusal`: seeds a real permissive `ConversionReport` from `DecodeMessagesRequest` + `RenderChatRequest`, proves the clean report passes, deletes the `tool_result_error_status` entry, and requires the strict-policy refusal detector.
- `reorder_usage_before_final_delta` -> `usage_order`: corrupts the terminal usage object so the required total is absent.
- `lose_signature` -> `signature_lost`: removes emitted signature facts and the corresponding report entry from a real Gemini signature trace.
- `duplicate_terminal` -> `duplicate_terminal`: appends a second terminal event.
- `bypass_budget` -> `eof_truncation`: injects an EOF/budget error into the trace.

Verified summary from `go test ./internal/transcode -v -args --integration`:

`integration: directions=8 [responses_chat,gemini_chat,gemini_responses,gemini_messages,messages_responses,responses_gemini,messages_gemini,messages_chat] vectors=56 invariants=10 [terminal_lifecycle,tool_identity,dense_tool_ordinals,zero_arg_braces,strict_canonical_json,real_report_gate,policy_refusal_gate,content_order,adversarial_corpus,mutation_detection] adversarial=6 mutants=8 clean=56 rejected=6 caught=8`

Independent review confirmed all eight unmutated seeds pass their checks and all eight mutants are detected by their named rules.
