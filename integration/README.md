# Integration Tests and Utilities

## Key Points

1. **Single-pathway execution:** ALWAYS run integration tests through [run-tests-in-docker-compose.sh](../hack/run-tests-in-docker-compose.sh) via GNU Make (`gmake integration-tests`, `gmake integration-tests-fast`, `gmake integration-tests-slow`, or `gmake integration-test.<name>`). Do **not** invoke `internal/integration/*` test binaries or `go test -integration` manually as a normal workflow, and do **not** add ad-hoc wrapper scripts or alternate runners outside Docker Compose.
2. **Discovery glob:** `integration/*.compose.yaml` defines the complete set of automated integration tests.
3. **Strict relative paths (repository root CWD):** All build contexts (`context: .`), `dockerfile:` paths, `extends.file:` references, and `include:` paths are relative to the repository root — never host-absolute paths.
   - **Sole exception (`include:` / `extends:` files):** Docker Compose resolves relative paths inside an imported/extended file against that file's own directory (for example `context: ..` and `dockerfile: Dockerfile` inside [shaper-compose-include.yaml](shaper-compose-include.yaml) and [agent-harness-compose-include.yaml](agent-harness-compose-include.yaml)). State this explicitly at the top of every include file.
4. **Offline, self-contained execution:** Automated `integration/*.compose.yaml` suites must not depend on any external network resource or credential at runtime. Once images are built, execution must succeed completely offline. Enforce this structurally in every automated compose file by declaring:
   ```yaml
   networks:
     default:
       internal: true
   ```
   Do not require `.env` files, host config, or host port bindings (`ports:`) in automated suites.
5. **No meta-tests or smoke tests for test utilities:** Every committed `integration/*.compose.yaml` suite must verify real, substantive product behaviour (transcoding, reasoning replay, principal isolation, reference stores, key lifecycle/reload, telemetry, or real AI agent multi-turn workflows) — never write committed smoke tests whose purpose is testing a helper container or test utility itself.

## Profiles and Directives

`hack/run-tests-in-docker-compose.sh` and `project.mk` support comment directives at the top of any `integration/*.compose.yaml` file:

- `#test:profile:slow` — classifies the suite as slow (`gmake integration-tests-slow`; `gmake integration-tests` runs fast suites first, then slow suites). Omit for fast suites.
- `#test:extra-up-args: <args>` — appends extra `docker compose up` flags (for example `#test:extra-up-args: --attach=main --attach=shaper` to stream proxy logs alongside the test runner).

Optional environment variables honored by `hack/run-tests-in-docker-compose.sh`:

| Variable | Purpose |
| :--- | :--- |
| `TEST_COMPOSE_SERVICE` | Service whose exit code decides pass/fail (default: `main`). |
| `TEST_COMPOSE_PROJECT_NAME` | Compose project namespace (default: `integration-<repo-dir>`). |
| `TEST_COMPOSE_LOG_FILE` | File path to append full timestamped logs from all services after/on interrupt of each run. |
| `DOCKER_CMD` / `DOCKER_FLAGS` | Override the container CLI binary or global Docker flags. |

## Manual / External Suites (Explicit Exception)

If a future manual workflow genuinely requires external network access or operator-supplied credentials, place its compose file outside the automated glob (for example under `integration/manual/*.compose.yaml`) so `gmake integration-tests` never executes it automatically. Document required environment variables in that suite's header and invoke it only explicitly through `hack/run-tests-in-docker-compose.sh`.

### Live-vendor conformance (`integration/manual/live-vendor-conformance.compose.yaml`)

Opt-in conformance and capture harness: it drives the four client dialects through `shaper` to real vendor endpoints across a 3-turn tool loop with reasoning replay, asserting that each live vendor accepts every replayed turn. A vendor runs only when the operator supplies all of its variables (`LIVE_<VENDOR>_BASE_URL`, `LIVE_<VENDOR>_KEY`, `LIVE_<VENDOR>_MODEL` for `ANTHROPIC`, `OPENAI`, `GEMINI`, `CHAT`); unconfigured vendors are reported and skipped, and the run fails when none is configured. `shaper` receives secrets only through `-auth-source env:LIVE_..._KEY`, and every transcoded exchange is captured with `-transcode-flowlog-dir /captures` into the gitignored `integration/manual/captures/` (native passthrough exchanges are not transcoded and are not captured). A one-shot `captures-init` service makes the mounted capture directory writable by the non-root proxy on Linux. A redaction step rewrites credentials, org/project identifiers, and emails into `<vendor>-<scenario>.redacted.json`; raw captures never enter version control. Promoting a redacted capture into `internal/integration/mockupstream/fixtures/` is a manual operator decision recorded in `fixtures/PROVENANCE.md`.

### Real llama.cpp engine (`integration/real-engine-llamacpp.compose.yaml`, slow profile)

A genuine C++ `llama-server` (pinned immutable `ghcr.io/ggml-org/llama.cpp:server-b<build>` tag) serves a tiny Qwen3 GGUF with `--reasoning-format deepseek` and `deepseek-legacy`. The GGUF is downloaded once at image build time with a pinned SHA-256; runtime is fully offline and the ~400 MB download stays in the Docker build cache. It tolerates llama.cpp's non-standard `timings` extension and pins current behaviour exactly like the baseline matrix.

### Agentic CLI suites (`integration/ai-harnesses-vendor.compose.yaml`, `integration/ai-harnesses-byok.compose.yaml`, slow profile)

Both suites run each agentic CLI in its own isolated SSH container against the offline simulator through the scratch `shaper`, and assert only product-observable behaviour (the simulator's recorded upstream requests, `/workspace` effects, `/metrics`, stream lifecycle events) — never the model's prose.

- **Vendor suite:** claude-code, codex, gemini-cli, opencode, opencode-v1, copilot. Each target is driven through its assigned directions (native and cross-dialect), headless multi-turn, a scripted tool loop, mid-stream `SIGINT` (upstream cancel observed, `shaper_active` back to 0) plus a recovery prompt, and a mid-turn follow-up where its interaction mode supports one (`ptySteering` through a real PTY, or `headlessResume`; the pinned exceptions record the CLIs that never submit a scripted follow-up).
- **BYOK suite:** pi, droid, cline, kilo, qwen-code, crush, continue-cli, aider, goose, each with offline provider configs baked into its image target. Across the suite every upstream dialect is reached cross-dialect by at least two targets; each target proves tool execution where the CLI executes one (aider applies an edit block), `SIGINT` cancellation + recovery, a resumed follow-up where the CLI supports one headlessly, and a PTY follow-up for the interactive-only targets (pi, kilo, crush). pi also switches models mid-session across two upstream mounts.

### Reference-handle stores (`integration/envelope-reference-stores.compose.yaml`)

Two `shaper` replicas share the Redis 8 backend over `rediss://` with an ACL
user; Valkey 9 and Redis 6.0 (the single-argument `AUTH` form) are each served
by one replica. The driver hosts the scripted upstream and speaks RESP itself, so
it can assert what actually lands in the store (ciphertext only, a tampered
value fails closed) and can stop a dedicated Redis mid-run to prove the named
`reference_store_error` loss with no inline fallback. It also covers
authorize-then-delete single-use semantics across accounts, TTL expiry as a
clean miss, hybrid spillover, and keyless native scrubbing of a reference
handle.

### Envelope key lifecycle and reload (`integration/envelope-key-lifecycle-reload.compose.yaml`)

Two `shaper` containers race `init-file:` on a shared volume; one rotates on a
real `SIGHUP` (the driver joins the shaper's PID namespace) and the other on
`-transcode-envelope-key-reload-interval`. The suite also proves a corrupt
keyfile rolls back to the previous keyring, an `exec:` key helper and a
Kubernetes-style symlinked `file:` source serve envelopes, and a request
already in flight when the keyring rotates finishes on its pinned snapshot.

### Upstream chat replay (`integration/upstream-chat-replay.compose.yaml`)

One shaper mount per replay mode (`off`, `reasoning_content`, `reasoning`, `reasoning_details`, `google_extra_content`) serves all four client dialects toward a scripted chat upstream the driver hosts. Each mode restores exactly its own provider member and `off` restores none; a streamed turn is covered for every record family; and a second mount with the same mode but another upstream proves the account axis of the scope - a record from one backend is dropped by the other and still restores at home.

### Live Prometheus telemetry (`integration/telemetry-prometheus.compose.yaml`)

A real Prometheus v3 scrapes the shaper's `/metrics` every second over the compose network, and the driver queries it through the HTTP API. The target must be up, and envelope operations (with exact labels), bytes, a MAC-mismatch rejection, a successful keyring reload, reference-store operations and gauges, principal rejections, continuation hops, JWKS refreshes, signature-store operations, native scrubs, and upstream transformation reports must all appear as real series. It found two metric-wiring defects the in-process tests could not: a server collector created after the stores, and an unwired continuation observer.

### ChatGPT subscription (`integration/chatgpt-subscription.compose.yaml`)

The production scratch shaper serves Codex subscription mounts over HTTPS against the simulator's Codex backend and OAuth token profiles: HTTP SSE, WebSocket v2, explicit Lite, catalog-driven Lite, a WebSocket-refusing backend, and an enterprise-gateway mount. TLS material and mock credentials are generated at run time into named volumes (no private key is committed), and the driver asserts only what crossed the wire: converted requests arrive stateless and streaming with one consistent `session-id`/`thread-id`/`x-client-request-id`/`prompt_cache_key` affinity identity, no client credential or dialect header survives, the exported quota family carries the vendor's window, a JSON client receives one aggregated answer or the translated in-band error status, an expiring credential refreshes exactly once and persists its rotated grant atomically while preserving unknown document members, an `Unauthorized` 401 refreshes and retries once while a workspace 403 relays untouched, Lite shaping and the startup catalog select the Lite shape per model, native `/alpha/search` traffic loses the Responses-only cache controls, a refused WebSocket upgrade falls back to HTTP with the full context and honors its cooldown, one authenticated WebSocket serves a tool loop with prewarm and delta-only generations, the gateway inference header replaces the stored credential while its own headers are consumed and the account identity comes only from the token claims, reasoning and server-side compaction items cross sealed and come back as the backend's own inputs (which it verifies), a Responses-native client with its own session identity is served on the same mount, in-band `codex.rate_limits` telemetry is consumed (never client-visible) and overrides the header quota, five upstream failures open the circuit so the next request is refused before it reaches the backend (and the half-open probe closes it again), and a corrupt WebSocket frame ends in the exact 502 `api_error` terminal.

### Principal isolation and inbound mTLS (`integration/principals-and-mtls.compose.yaml`)

The production shaper runs behind a real Dex issuer, an nginx edge and a verified client certificate: a JWT principal, a trusted-header proxy principal, a spoofing peer that tries to forge that header from outside the trusted CIDR, and an mTLS-only principal. The driver asserts the gate's decisions (refusal before admission), that the dedicated credential headers never reach the upstream, and that the principal metric families carry their closed reasons.

### Core reasoning envelopes (`integration/reasoning-envelopes-core.compose.yaml`)

The production shaper against a scripted upstream the driver hosts. It proves sealing and restoration of opaque reasoning, the account and target axes of the scope (the principals suite proves the principal axis), keyless native scrubbing of proxy wrappers, the aggregate request budget, malformed and tampered refusals, a post-commit refusal honoring the SSE boundary, and the exported envelope metric families - asserted on wire bytes, never on prose.

### The transcode matrix (`integration/transcode-matrix-baseline.compose.yaml`)

Every valid (client dialect x upstream dialect) direction against a stateful adversarial upstream simulator that imports no product package: Messages, Responses, Gemini and Interactions clients against Messages, Responses, Gemini, Interactions and Chat upstreams, streaming and non-streaming, across text, multi-turn tool loops, reasoning replay, mid-stream cancellation, queue-comment tampering, 429/503, envelope leakage and model switching. Each cell is a pinned expectation, so an unjustified override is visible in the diff.

### Why `amp` is not a harness target

`amp` (`@ampcode/cli`) requires `amp login` and routes custom-URL requests from Amp's cloud servers rather than the local container, so it cannot run inside `networks: default: internal: true`.

## Offline Upstream Simulator (`internal/integration/mockupstream`)

Where a suite needs a full multi-profile vendor surface it talks to one adversarial upstream simulator instead of a permissive in-test mock; the remaining suites script their upstream inside the test driver. The simulator is its own Compose service (`integration/upstream-sim-compose-include.yaml`, service `upstream`) built from `internal/integration/mockupstream/Dockerfile`, with upstream traffic on `:18080` and a control API on `:18081`.

- **Profiles:** 16 vendor personalities plus the Codex subscription backend and its OAuth token endpoint, each mounted under `/p/<profile>` (the provider `-upstream` is `http://upstream:18080/p/<profile>`), covering Anthropic Messages, OpenAI Responses, Gemini GenerateContent, Gemini Interactions, OpenAI Chat Completions, and the ChatGPT Codex subscription surface (HTTP SSE and WebSocket v2). Each profile validates requests against the published vendor contract with its own strictness rules and renders vendor-shaped JSON/SSE responses from embedded golden fixture templates (`fixtures/<profile>/`, provenance in `fixtures/PROVENANCE.md`).
- **Control API:** `harnessctl sim` scripts turns (`{"turns":[...]}`), inspects exactly what the proxy sent (`/control/requests`, raw bodies base64-encoded), reads stream lifecycle records (`/control/events`, including `upstreamCanceled`), releases held streams, and waits for a hold.
- **Signature model:** every opaque artifact a profile issues is an HMAC over a profile-specific canonical binding, so a dropped, reordered, mutated, cross-profile, or cross-conversation artifact is detected exactly the way the vendor detects it.
- **Import firewall:** neither the simulator, nor `harnessctl`, nor any `internal/integration/<suite>` test package imports a package of this module. Verify with `go list -deps ./internal/integration/mockupstream ./internal/integration/harnessctl | grep 'github.com/joeycumines/ai-concurrency-shaper/' | grep -v '/internal/integration/'` printing nothing (the root packages themselves appear in `go list -deps` output).

## Test Driver (`internal/integration/harnessctl`)

`harnessctl` is a `package main` helper copied into every suite's `main` image (strict `deadcode` treats each `main` as a root, so shared integration code never needs `.deadcodeignore` entries). Subcommands: `wait` (metrics/HTTP/SSH readiness), `ssh` (headless run), `pty` (interactive SSH session on a real local PTY, scripted with send/expect/ctrl-c/sim-wait/sim-release/sleep steps and ANSI-stripped transcript output), `scrape` (one Prometheus family as JSON), `promql` (query a real Prometheus), `sim` (the simulator control API, including OAuth grant seeding), `signal` (send `SIGHUP`/`SIGTERM`/`SIGINT` to a named process by scanning `/proc`, used with a `pid: "service:shaper"` join), `keygen` (one fresh envelope key line, used as an `exec:` helper), and `tlscert` (a fresh CA and SAN certificate at run time, so no private key is committed).

## Implementation Conventions

- **Expectation tables pin behaviour, they never define it:** a matrix suite records the CURRENT behaviour of every cell (status, stream error terminal, missing carrier) in a table inside the suite, filled only from observed runs and reviewed cell by cell. A later product change flips exactly the cells it fixes in the same commit; a cell is never edited to hide a regression. Test helpers assert product-observable behaviour (HTTP/SSE bodies, recorded upstream requests), never the product's own source text.

- **Reusable compose snippets:** Shared service fragments live under `integration/` and MUST NOT end with `.compose.yaml` — use the `*-compose-include.yaml` suffix (for example [shaper-compose-include.yaml](shaper-compose-include.yaml) and [agent-harness-compose-include.yaml](agent-harness-compose-include.yaml)).
- **Go integration test packages (`internal/integration/<kebab-case-name>`):**
  - Co-locate Go test drivers under `internal/integration/<kebab-case-name>/` using kebab-case directory names and `package integration` (test-only `*_test.go` files).
  - Each package implements `TestMain(m *testing.M)` using the standard `flag` package:
    ```go
    var integrationTestEnabled = flag.Bool("integration", false, "Run integration tests.")

    func TestMain(m *testing.M) {
    	flag.Parse()
    	if len(flag.Args()) != 0 {
    		log.Fatalf("unexpected arguments: %v", flag.Args())
    	}
    	if !*integrationTestEnabled {
    		log.Println("integration tests disabled; run via Docker Compose (see integration/README.md)")
    		os.Exit(0)
    	}
    	// ... readiness waits and setup ...
    	os.Exit(m.Run())
    }
    ```
  - Never use Go build tags to segment integration tests. Regular `go test ./...` compiles the package and exits 0 immediately without touching Docker.
  - Each package provides `internal/integration/<name>/Dockerfile` built with `context: .`, compiling a static `CGO_ENABLED=0` test binary via `go test -c -o /usr/local/bin/integration.test ./internal/integration/<name>` and invoking it as the Compose `main` service with `ENTRYPOINT ["/usr/local/bin/integration.test", "-integration", "-test.v"]` (or the equivalent `command`).
  - **NEVER install AI CLI tools into the `main` test container.** Keep `main` minimal (Go test binary + `openssh-client` + `ca-certificates` on `alpine:3.25`); every AI agent tool runs in its own separate Compose service container driven over SSH.
- **Readiness against the `scratch` proxy image:** The root [Dockerfile](../Dockerfile) builds a minimal `FROM scratch` production image with no shell, `curl`, or `wget`. Do not add a shell or probe tools to the production image; wait for readiness from the `main` test binary (TCP dial or HTTP `GET` against `-metrics-bind` `/metrics`).
- **Avoid host collisions:** Never publish fixed host ports in automated compose files; communicate strictly over Compose service DNS inside the isolated `internal: true` network.

## Target Runtimes and Trusted Container Images

Prefer **Docker Hub Official Images** (`golang:...`, `alpine:...`, `redis:...`, `valkey/valkey:...`, `nginx:...`, `oven/bun:...`) for local unauthenticated execution (public ECR's short-interval anonymous rate limit is restrictive without AWS auth), and official project registries (`ghcr.io`, `quay.io`) for CNCF/ecosystem tools. Always pin explicit minor or patch version tags rather than floating `:latest` (the sole trusted exception is `bun-install@latest` when bootstrapping `bun-install`).

| Role | Recommended Trusted Image | Notes |
| :--- | :--- | :--- |
| Go builder / test compilation | `golang:1.27.5` | Matches `go.mod`; compile static binaries with `CGO_ENABLED=0`. |
| Minimal rootfs / cert & shell utils | `alpine:3.25` | Used by the root `Dockerfile` (`scratch` rootfs) and the `agent-harness.dockerfile` base. |
| Musl Bun binary source | `oven/bun:1.4.5-alpine` | Official musl-linked Bun copied into `alpine:3.25` (Alpine 3.25 apk does not package `bun`). Use `oven/bun:1.4.5-slim` only if a specific agent tool target requires a glibc fallback stage. |
| Reference store (modern Redis / RESP3) | `redis:8.12.2-alpine` | TLS (`rediss://`), ACL users, and the full RESP3 surface |
| Reference store (Valkey drop-in) | `valkey/valkey:9.2.2-alpine` | Verifies BSD-licensed Valkey compatibility alongside Redis |
| Reference store (legacy Redis < 6.2) | `redis:6.0-alpine` | Verifies the single-argument `AUTH` form and that the unconditional Lua compare-and-delete works unchanged on an old server |
| Trusted reverse proxy / mTLS edge | `nginx:1.29-alpine` (or `caddy:2-alpine`, `envoyproxy/envoy:v1.40.2`) | Exercises real reverse-proxy `trusted-header` CIDR acceptance/spoofing and TLS/mTLS termination. |
| OIDC / JWKS Identity Provider | `ghcr.io/dexidp/dex:v2.46.1-alpine` (or `ghcr.io/navikt/mock-oauth2-server:3.0.1`) | Real OIDC discovery + JWKS rotation; pair with an in-network Go JWKS server for deterministic RS256/PS256/ES256/ES384/ES512/EdDSA and negative algorithm-confusion tests. |
| Prometheus live scrape validation | `quay.io/prometheus/prometheus:v3.16.0` | Verifies real Prometheus scraping, parsing, and PromQL queries against `-metrics-bind`. |

## Multi-Target SSH Agent Harness Image (`integration/agent-harness.dockerfile`)

All agentic AI CLI tools are built as separate named targets from the single multi-target [agent-harness.dockerfile](agent-harness.dockerfile) (paired with [agent-harness-compose-include.yaml](agent-harness-compose-include.yaml) for ephemeral per-run Ed25519 SSH key generation — zero committed private keys):

- **Shared `base` stage:** `alpine:3.25` + musl-native `bun` + `bun-install` bootstrapped per its README (`bun add -g bun-install@latest`) + shared `BUN_INSTALL=/usr/local/bun` / `BUN_INSTALL_BIN=/usr/local/bin` on `PATH` (for login shells, non-login shells, and non-interactive SSH exec) + `openssh-server` (`AllowUsers agent`, `PubkeyAuthentication yes`, `PermitTTY yes`, `AcceptEnv *`, `UseDNS no`) + writable git-initialized `/workspace`.
- **Adding agent targets:**
  1. **Explicitly check the latest version** of each npm package directly from `https://registry.npmjs.org/<pkg>/latest` before pinning it.
  2. Prefer Alpine (`FROM base AS <tool>`) and install via `bun-install --bun -p <pkg>@<verified-version>` (adding `--trust <pkg>` only when lifecycle scripts or release-age exemption are needed), followed by `chmod -R a+rX /usr/local/bun /usr/local/bin`.
  3. Only if a specific tool's native prebuilt binary empirically fails on Alpine/musl, add a `base-glibc` stage in the same `integration/agent-harness.dockerfile` (mirroring identical `agent` user, `/workspace`, Bun/`bun-install` `PATH`, and `sshd` config) and base ONLY that tool target on `base-glibc`.
- **Major agentic AI coding tools targeted (npm unless stated):**
  - `@anthropic-ai/claude-code` (`claude`)
  - `@openai/codex` (`codex`)
  - `@google/gemini-cli` (`gemini`)
  - `@opencode/cli` (`opencode` v2) and `opencode-ai` (`opencode` v1, matching `-opencode` preset)
  - `@github/copilot` (`copilot`)
  - `cline` (`cline`)
  - `@kilocode/cli` (`kilo`, `kilocode`)
  - `@earendil-works/pi-coding-agent` (`pi`; the former `@mariozechner/pi-coding-agent` was deprecated in May 2026)
  - `@qwen-code/qwen-code` (`qwen`)
  - `@charmland/crush` (`crush`)
  - `@continuedev/cli` (`cn`)
  - `droid` (`droid`, offline BYOK via `customModels`)
  - `aider-chat` (`aider`, PyPI; installed into a venv on the `base-glibc-python` stage)
  - `goose` (`goose`, GitHub release `block/goose`; SHA-256-verified tarball on the `base-glibc` stage)
- **Execution model:** Include [agent-harness-compose-include.yaml](agent-harness-compose-include.yaml) to provision the shared `ssh-auth` volume and `ssh-init` keygen service. Each agent runs in its own isolated Compose service container (`build: { context: ., dockerfile: integration/agent-harness.dockerfile, target: <tool> }`, `volumes: [ssh-auth:/run/ssh-auth:ro]`, `depends_on: { ssh-init: { condition: service_completed_successfully } }`), driven by the `main` Go test container over SSH (`ssh` / `ssh -tt` PTY + `github.com/creack/pty` for interactive multi-turn prompts, real tool loops, and `SIGINT` mid-stream cancellation) against `http://shaper:8080` inside `networks: default: internal: true`.
