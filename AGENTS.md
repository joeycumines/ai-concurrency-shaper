# Mandatory for ALL readers

**This file intentionally contains no directory layout, file listing, or code structure details.**
Providing structural information here makes agents lazy, as they stop exploring source files, i.e. they guess. Don't guess. Read the actual code. Every time.

## Working discipline

- **Code is not proof of intent.** The repository shows how the proxy is built today, not why it must stay that way. When asked whether behaviour should change, trace the real code paths and reason from first principles — security, protocol contracts, runtime environments, trade-offs. Never rationalize an existing default or guard as "structural". A change merges when it makes the proxy better for an operator who knows nothing about how it was made. Hold every feature, flag, tool, and document to these rules; a change that fails one is redesigned or deleted, however much work it took.
- **Only the operator makes settled rulings.** A decision an agent made is recorded as reasoning and stays open to revision. **Never weaken, remove, or silently reinterpret an invariant in this file or a scoped `AGENTS.md` without explicit operator approval.** If the requested work seems to require it, say so and stop for the ruling.
- **Claims match the code.** "Supported", "covered", and "proven" describe what a reader can reproduce now. Do not claim verification that was not run.
- **No session-scoped artefacts.** Code, comments, commits, and documents must never reference blueprint task numbers, review-round ids, incident nicknames, or temporary research files. Cite the observed behaviour or a commit instead; a session reference is meaningless to anyone without the same context.
- **The proxy's scope is not limited to what an analysis finds convenient.** Anything a client needs in order to work — including stateful harness behaviour such as agent/thread lifecycles, mailboxes, and profile routing — can only live here, so never rule work out as "out of scope".
- **The repository holds the product.** Probes of live vendors, account-specific harnesses, experiment reports, coverage ledgers, and progress inventories stay in gitignored scratch. Production code never imports verification code.
- **Explore, don't guess.** Read the actual code before making a claim or an edit.

## Configuration, secrets, and output

- **CLI flags only.** All configuration options are defined as command-line flags. Environment variables are strictly banned unless the operator grants an exception (secrets are the notable one); an environment variable parsed within business logic, and an implicit XDG/`$HOME` path, are never permitted.
- **Secrets are explicit sources, not hidden lookups.** A secret flag names where its value comes from — `env:VAR`, `file:PATH`, `exec:...`, or the inline `base64:` grammar of the `-rc-*` material flags — as that flag documents. Ephemeral in-memory `crypto/rand` material is runtime state, not configuration. Never log, journal, or expose a secret beyond what its documented output channel allows.
- **Knobs earn their flag.** Add one only when an operator has a real choice where both values are correct; wire it through every path it names and document it in the same change.
- **Logs vs. TUI and journal.** TUI output is not captured anywhere and is visible only to the local operator during an interactive session. Do not redact secrets from TUI display — the journal and TUI may show raw credential headers and URLs. Logging must be explicit about what is logged: never log arbitrary HTTP headers, which may contain secrets; every log line must be safe in captured, non-interactive output.

## Testing discipline

- **Tests verify correctness; they do not define the solution.** Tests prove that implementation obeys product requirements, specifications, and architectural invariants. If a test contradicts a documented contract or a real invariant, treat it as a failed hypothesis: inform the operator or correct the test to assert the true invariant honestly. Never contort business logic, introduce artificial asymmetries, or reward-hack production code to keep a test green.
- **Tests name observable behaviour.** A test asserts what a caller can see, and must fail when the production behaviour it names is wrong. Pinning source text, a marker method, an accessor, file presence, or another test to reach a coverage or mutation count is not a test.
- **No meta tests** unless explicitly requested. Never test documentation, the presence or absence of an artefact, or another checker instead of the program's own behaviour.
- **Cover failure paths.** A green happy path does not verify null, malformed, cancelled, or adversarial inputs.

## Product

This is a **stealth reverse proxy** with bounded concurrency and a TUI dashboard.

- It sits in front of one or more upstream HTTP APIs (e.g. LLM providers).
- Certain request routes (method + path, e.g. `POST /v1/messages`) are "limited" — concurrency-bound and queued.
- By default, requests outside the limited set pass through freely — no introspection beyond route matching.
- It is by default completely transparent to request and response content. Transcoding must provide the strongest guarantees of request/response integrity and is strictly opt-in, with allowances for compatibility.
- Blocking (synchronous) request semantics mean the client call blocks until the proxy can admit it — this avoids the client needing its own backoff/retry logic.
- The TUI (charm/bubbletea v2) visualizes concurrency, queue state, and live metrics.
- The binary is `go install`-able from `github.com/joeycumines/ai-concurrency-shaper`.

Product-wide invariants:

- **Identifiers are opaque.** A model id, provider name, hostname, or version string is matched only against operator configuration. The proxy never infers behaviour from the spelling of a name.
- **The upstream owns its rules.** Forward what the dialect can express and relay the upstream's own error. A local refusal or rewrite needs a conversion reason (the target dialect cannot carry the content), so a guard against what some vendor might reject stays out.
- **Paths are the operator's.** Only a configured route is intercepted. An unmapped path (a health check, a token counter) passes through, because the upstream may serve it.

## Admission and breaker invariants

The product exists so an upstream never *observes* more concurrency than configured: providers detect excess concurrency on their side, with their own accounting lag, and respond with 429s or temporary bans. This admission core was hard to get right; every change must preserve:

- A limited request holds its route slot (and the global slot, when configured) from before anything reaches the upstream until the exchange ends. Both slots are released together, after any hold.
- Holds cover the provider's accounting lag: the release cooldown on every release, the cancel cooldown when a client leaves after an upstream attempt started, and after an upstream failure the breaker's phantom penalty (or `-failure-hold` with the breaker off). A failure the upstream already reported keeps its hold even if the client disconnects; only an ambiguous outcome (no upstream status, or a proxy-generated error) after a client abort is suppressed.
- Breaker state changes only through a request's single admission decision and the resolution of that admission (success, failure, or probe cancellation). The only read-only checks are a would-admit query and the queue-depth bound, so rejecting a request before admission (open circuit, queue depth) never changes breaker state or probe epochs. A request admitted to wait for a slot that then times out, or that is cancelled before reaching upstream, cancels its own probe: the epoch advances and no other probe is touched. Every admitted `HALF_OPEN` probe is resolved or cancelled on every path. A probe superseded after going stale stays live until it resolves or is cancelled, so its success can still close the breaker.
- Only definitive upstream outcomes feed the breaker. Local failures (conversion errors, proxy-generated responses, local panics, signer failures, downstream write failures) and client aborts are neither success nor failure.
- With `-queue-comments`, the `200` SSE commit happens only after breaker admission. After it, every failure is a failed close (a comment or a dialect error event); classification and the journal read the status the exchange actually observed after the commit, never the commit's own `200`. That `200` is still the status the client received, so status metrics count it.
- Blocking is the contract: a waiting request is turned away only by an explicit bound (`-queue-depth`, `-queue-timeout`) or an open breaker.

## Scoped Invariants (Read Before Acting)

Several harnesses (Codex CLI, Google Antigravity, Copilot CLI subfolder tasks, pre-read planning/Q&A, or Bash-first turns) do not auto-load nested `AGENTS.md` files. Before editing, reviewing, or answering design questions in a scoped area — including config or proxy wiring for it — read the matching file first (skip if already in context):

- `internal/transcode/AGENTS.md` — mandatory for protocol transcoding, native passthrough, wire contracts, loss policies, reasoning/thinking blocks, multi-target/profile dispatch, and transcoded streaming.
