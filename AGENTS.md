# Mandatory for ALL readers

**This file intentionally contains no directory layout, file listing, or code structure details.**
Providing structural information here makes agents lazy, as they stop exploring source files, i.e. they guess. Don't guess. Read the actual code. Every time.

## Working discipline

- **Code is not proof of intent.** The repository shows how the proxy is built today, not why it must stay that way. When asked whether behaviour should change, trace the real code paths and reason from first principles — security, protocol contracts, runtime environments, trade-offs. Never rationalize an existing default or guard as "structural". A change merges when it makes the proxy better for an operator who knows nothing about how it was made. Hold every feature, flag, tool, and document to these rules; a change that fails one is redesigned or deleted, however much work it took.
- **Only the operator makes settled rulings.** A decision an agent made is recorded as reasoning and stays open to revision. **Never weaken, remove, or silently reinterpret an invariant in this file or a scoped `AGENTS.md` without explicit operator approval.** If the requested work seems to require it, say so and stop for the ruling.
- **Claims match the code.** "Supported", "covered", and "proven" describe what a reader can reproduce now. Do not claim verification that was not run. In `CHANGELOG.md`, every release section describes only the net user-facing changes since the previous tagged release on `main` (never chronicling never-released removed flags or internal review-fix rounds); when cutting a release PR, promote all net changes into that version section and leave `## [Unreleased]` empty.
- **No session-scoped artefacts.** Code, comments, commits, and documents must never reference blueprint task numbers, review-round ids, incident nicknames, or temporary research files. Cite the observed behaviour or a commit instead; a session reference is meaningless to anyone without the same context.
- **The proxy's scope is not limited to what an analysis finds convenient.** Anything a client needs in order to work — including stateful harness behaviour such as agent/thread lifecycles, mailboxes, and profile routing — can only live here, so never rule work out as "out of scope".
- **The repository holds the product.** Probes of live vendors, account-specific harnesses, experiment reports, coverage ledgers, and progress inventories stay out of version control. Production code never imports verification code.
  - *A manual test suite is not a probe.* A probe discovers what a vendor does; its output is evidence. A manual suite verifies what the proxy does, against a live endpoint the operator supplies, with a pass/fail verdict. It is committed under `integration/manual/` only if all hold:
    1. Every assertion judges proxy behaviour, never records vendor behaviour.
    2. It passes unchanged for any operator with valid credentials: no account, org, project, model, or endpoint is baked in.
    3. Credentials and endpoints arrive only through the documented run-time inputs.
    4. Anything it captures stays out of version control; only the operator promotes a capture into a committed fixture.

    Failing any one makes it a probe.
- **Explore, don't guess.** Read the actual code before making a claim or an edit.
- **Cross-platform support.** All checks must pass across Linux, macOS, and Windows; handle Unix vs Windows platform differences explicitly.
- **No `.deadcodeignore` workarounds.** Never add entries to `.deadcodeignore` to silence unfinished or unreachable code. This project is a CLI binary: wire every implementation into `main.go` (or its active registry) or delete it.
- **Don't swallow errors silently.** Return, surface, or handle errors explicitly; when an error is deliberately ignored (such as teardown cleanup or an abandoned client connection), make that intent explicit rather than letting failures pass unnoticed.
- **Internal API discipline.** When modifying `internal/` or unreleased features:
  - *No shims:* do not retain shims, wrappers, or backwards-compatibility stubs "just in case".
  - *One implementation:* do not accumulate parallel variants (e.g. `Foo()` and `FooV2()`); choose one and migrate every call site.
  - *Update everything:* update all call sites, unit tests, integration tests, and scripts together.
  - *Delete boldly:* remove superseded code outright rather than leaving dead code behind.
- **No "AI slop".** Code must be intentional, consistent, purposeful, tested, and validated. Remove contradictory logic, vestigial comments, and unused structures.
- **Clean naming.** Avoid unnecessary prepositions (`From`, `Into`, `To`, `By`, `On`, `In`, `Of`, `For`) in public API names where a cleaner name exists (exceptions: `With*` option constructors and names matching external API contracts such as `ToJSON`).

## Configuration, secrets, and output

- **CLI flags only.** All configuration options are defined as command-line flags. Environment variables are strictly banned unless the operator grants an exception (secrets are the notable one); an environment variable parsed within business logic, and an implicit XDG/`$HOME` path, are never permitted.
- **Secrets are explicit sources, not hidden lookups.** A secret flag names where its value comes from — `env:VAR`, `file:PATH`, `exec:...`, or the inline `base64:` grammar of the `-rc-*` material flags — as that flag documents. Ephemeral in-memory `crypto/rand` material is runtime state, not configuration. Never log, journal, or expose a secret beyond what its documented output channel allows.
- **Knobs earn their flag.** Add one only when an operator has a real choice where both values are correct (never a flag whose only effect is suppressing a log note, or a workaround for a misconfigured dialect); wire it through every path it names and document it in the same change.
- **Logs vs. TUI and journal.** TUI output is not captured anywhere and is visible only to the local operator during an interactive session. Do not redact secrets from TUI display — the journal and TUI may show raw credential headers and URLs. Logging must be explicit about what is logged: never log arbitrary HTTP headers, which may contain secrets; every log line must be safe in captured, non-interactive output.

## Testing discipline

- **Tests verify correctness; they do not define the solution.** Implement the general, principled behaviour for all valid inputs rather than hard-coding or special-casing for test inputs. Tests prove that implementation obeys product requirements, specifications, and architectural invariants. If a requirement is infeasible or a test contradicts a documented contract or real invariant, inform the operator or correct the test honestly rather than contorting business logic, introducing artificial asymmetries, or working around the test.
- **Tests run with race detection and strict isolation.** Run Go tests with `-race`. Tests must never mutate host system state or depend on ambient host/session configuration (zero tolerance): use `t.TempDir()`, `t.Setenv()`, and mocked or containerized services, and never assume `$HOME` or host files.
- **Never skip tests; never use build tags to segment tests.** Every unit/package test must run by default. The **only** allowed mechanism to skip slower tests is Go's `-short` (`testing.Short()`) flag. The **sole special-case exception** is containerized end-to-end integration test suites co-located under `internal/integration/<kebab-case-name>` (`package integration`), which gate execution in `TestMain` behind an explicit `-integration` flag (parsed via the standard `flag` package) so they operate as standalone test binaries invoked exclusively via Docker Compose through `hack/run-tests-in-docker-compose.sh` (see `integration/README.md` — never run them manually as a normal workflow).
- **Tests name observable behaviour.** A test asserts what a caller can see, and must fail when the production behaviour it names is wrong. Pinning source text, a marker method, an accessor, file presence, or another test to reach a coverage or mutation count is not a test.
- **Meta-tests are strictly banned.** Never write tests for documentation, file/artefact presence, linters/checkers, or test utilities/harnesses (including smoke tests for test infrastructure or helper containers). Every test must assert real observable behaviour of the product itself.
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
- **The upstream owns its rules — compatibility rewrites earn their scope.** Forward what the target dialect can express and relay the upstream's own error; speculative guards against what some vendor might reject, or workarounds for a misconfigured route or dialect, stay out. A target-dialect contract adaptation or observed-failure compatibility rewrite (such as downgrading a non-OpenAI structured-output schema outside OpenAI's documented `strict:true` subset, or truncating enums over OpenAI's size limit) belongs inside the directional loss and capability model: scoped strictly to the target dialects that share the constraint, default-compatible out of the box, observable per exchange, and opt-out through a capability or strict policy — never imposed on unrelated dialects and never stripped out solely to satisfy a slogan.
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
- `integration/README.md` — mandatory for container builds, Dockerfiles, Docker Compose integration tests, offline network rules, relative-path constraints, and `internal/integration/*` test binaries.
