# syntax=docker/dockerfile:1
# Multi-target Alpine/Bun/OpenSSH image for isolated agent CLI containers (`FROM base AS <tool>`).
# Pin verified npm versions via `bun-install --bun -p <pkg>@<ver>`; add a glibc base stage only if a tool fails on musl.

ARG ALPINE_VERSION=3.25
ARG BUN_VERSION=1.4.5
ARG BUN_INSTALL_VERSION=latest

FROM oven/bun:${BUN_VERSION}-alpine AS bun-bin

FROM alpine:${ALPINE_VERSION} AS base

ARG BUN_INSTALL_VERSION=latest

# libgcc/libstdc++ are required by the musl-linked Bun binary.
RUN set -eu; \
    apk upgrade --no-cache --no-progress --no-interactive; \
    chmod 1777 /tmp; \
    apk add --no-cache --no-progress --no-interactive \
        bash \
        ca-certificates \
        coreutils \
        curl \
        git \
        gzip \
        jq \
        libgcc \
        libstdc++ \
        netcat-openbsd \
        openssh-client \
        openssh-server \
        procps \
        ripgrep \
        tar \
        tzdata; \
    update-ca-certificates

COPY --link --from=bun-bin /usr/local/bin/bun /usr/local/bin/bun
RUN ln -sf /usr/local/bin/bun /usr/local/bin/bunx

# Share Bun's global store across root builds and non-root `agent` SSH sessions.
ENV BUN_INSTALL=/usr/local/bun \
    BUN_INSTALL_BIN=/usr/local/bin \
    PATH="/usr/local/bun/bin:/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin"

RUN set -eu; \
    mkdir -p /usr/local/bun/bin; \
    bun add -g "bun-install@${BUN_INSTALL_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin/bun /usr/local/bin/bunx /usr/local/bin/bun-install; \
    bun --version; \
    bun-install --help >/dev/null

# Unlock shadow entry (`!` -> `*`) so Alpine sshd accepts pubkey auth without a password.
RUN set -eu; \
    addgroup -g 1000 agent; \
    adduser -D -u 1000 -G agent -s /bin/bash -h /home/agent agent; \
    sed -i 's/^agent:!/agent:*/' /etc/shadow; \
    mkdir -p /workspace /home/agent/.ssh /home/agent/.claude /home/agent/.gemini /home/agent/.codex /home/agent/.config/opencode /home/agent/.factory /run/agent-ssh /etc/ssh/sshd_config.d; \
    chown -R agent:agent /workspace /home/agent /run/agent-ssh; \
    chmod 0700 /home/agent/.ssh /run/agent-ssh; \
    su -s /bin/sh agent -c 'git config --global user.name "Integration Agent" && git config --global user.email "agent@integration.local" && git config --global init.defaultBranch main && git config --global safe.directory /workspace && git init -q /workspace'

COPY --chmod=0644 <<'EOF' /etc/profile.d/bun.sh
export BUN_INSTALL=/usr/local/bun
export BUN_INSTALL_BIN=/usr/local/bin
export PATH="/usr/local/bun/bin:/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin"
EOF

COPY --chmod=0644 <<'EOF' /etc/ssh/sshd_config.d/99-agent-harness.conf
Port 22
ListenAddress 0.0.0.0
PasswordAuthentication no
KbdInteractiveAuthentication no
ChallengeResponseAuthentication no
PubkeyAuthentication yes
PermitRootLogin no
AllowUsers agent
PermitTTY yes
AllowTcpForwarding yes
AcceptEnv *
SetEnv PATH=/usr/local/bun/bin:/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin BUN_INSTALL=/usr/local/bun BUN_INSTALL_BIN=/usr/local/bin
ClientAliveInterval 15
ClientAliveCountMax 3
UseDNS no
AuthorizedKeysFile /run/agent-ssh/authorized_keys
EOF

# Generates an ephemeral per-run Ed25519 keypair into a shared volume.
COPY --chmod=0755 <<'EOF' /usr/local/bin/agent-harness-keygen.sh
#!/bin/sh
set -eu
OUT_DIR="${AGENT_SSH_KEY_DIR:-/run/ssh-auth}"
mkdir -p "${OUT_DIR}"
rm -f "${OUT_DIR}/id_ed25519" "${OUT_DIR}/id_ed25519.pub"
ssh-keygen -q -t ed25519 -N "" -C "integration-ephemeral" -f "${OUT_DIR}/id_ed25519"
chmod 0600 "${OUT_DIR}/id_ed25519"
chmod 0644 "${OUT_DIR}/id_ed25519.pub"
EOF

COPY --chmod=0755 <<'EOF' /usr/local/bin/agent-harness-entrypoint.sh
#!/bin/sh
set -eu

ssh-keygen -A >/dev/null 2>&1

AUTH_KEYS="/run/agent-ssh/authorized_keys"
# /run is a tmpfs at runtime; Debian's sshd additionally requires its
# privilege-separation directory.
mkdir -p /run/agent-ssh /run/sshd

if [ -n "${AGENT_SSH_AUTHORIZED_KEY:-}" ]; then
    printf '%s\n' "${AGENT_SSH_AUTHORIZED_KEY}" > "${AUTH_KEYS}"
elif [ -f "${AGENT_SSH_AUTHORIZED_KEY_FILE:-/run/ssh-auth/id_ed25519.pub}" ]; then
    cp "${AGENT_SSH_AUTHORIZED_KEY_FILE:-/run/ssh-auth/id_ed25519.pub}" "${AUTH_KEYS}"
else
    echo "FATAL: no SSH authorized key provided (set AGENT_SSH_AUTHORIZED_KEY or mount AGENT_SSH_AUTHORIZED_KEY_FILE)" >&2
    exit 1
fi

chown -R agent:agent /run/agent-ssh
chmod 0700 /run/agent-ssh
chmod 0600 "${AUTH_KEYS}"

exec /usr/sbin/sshd -D -e
EOF

WORKDIR /workspace

EXPOSE 22

HEALTHCHECK --interval=2s --timeout=2s --start-period=1s --retries=15 \
    CMD nc -z 127.0.0.1 22

ENTRYPOINT ["/usr/local/bin/agent-harness-entrypoint.sh"]

# ---
# glibc fallback base (only for tools that empirically fail on musl/Bun).

FROM oven/bun:${BUN_VERSION}-slim AS bun-glibc

FROM node:22.24.0-bookworm-slim AS node-bin

FROM debian:bookworm-20261218-slim AS base-glibc

ARG BUN_INSTALL_VERSION=latest

ENV BUN_INSTALL=/usr/local/bun \
    BUN_INSTALL_BIN=/usr/local/bin \
    PATH="/usr/local/bun/bin:/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin"

RUN set -eu; \
    chmod 1777 /tmp; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        git \
        jq \
        netcat-openbsd \
        openssh-client \
        openssh-server \
        procps \
        ripgrep; \
    rm -rf /var/lib/apt/lists/*

COPY --link --from=bun-glibc /usr/local/bin/bun /usr/local/bin/bun
COPY --link --from=node-bin /usr/local/bin/node /usr/local/bin/node
COPY --link --from=node-bin /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --link --from=node-bin /usr/local/bin/npm /usr/local/bin/npm
COPY --link --from=node-bin /usr/local/bin/npx /usr/local/bin/npx

RUN set -eu; \
    ln -sf /usr/local/bin/bun /usr/local/bin/bunx; \
    mkdir -p /usr/local/bun/bin; \
    bun add -g "bun-install@${BUN_INSTALL_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin/bun /usr/local/bin/bunx /usr/local/bin/bun-install; \
    bun --version; \
    node --version

# Mirror the base stage exactly: same agent uid/gid, workspace, sshd drop-in,
# keygen and entrypoint scripts, and healthcheck.
RUN set -eu; \
    groupadd -g 1000 agent; \
    useradd -u 1000 -g agent -m -d /home/agent -s /bin/bash agent; \
    usermod -p '*' agent; \
    mkdir -p /workspace /home/agent/.ssh /home/agent/.claude /home/agent/.gemini /home/agent/.codex /home/agent/.config/opencode /home/agent/.factory /run/agent-ssh /etc/ssh/sshd_config.d; \
    chown -R agent:agent /workspace /home/agent /run/agent-ssh; \
    chmod 0700 /home/agent/.ssh /run/agent-ssh; \
    su -s /bin/sh agent -c 'git config --global user.name "Integration Agent" && git config --global user.email "agent@integration.local" && git config --global init.defaultBranch main && git config --global safe.directory /workspace && git init -q /workspace'

COPY --from=base /etc/profile.d/bun.sh /etc/profile.d/bun.sh
COPY --from=base /etc/ssh/sshd_config.d/99-agent-harness.conf /etc/ssh/sshd_config.d/99-agent-harness.conf
COPY --from=base /usr/local/bin/agent-harness-keygen.sh /usr/local/bin/agent-harness-keygen.sh
COPY --from=base /usr/local/bin/agent-harness-entrypoint.sh /usr/local/bin/agent-harness-entrypoint.sh

WORKDIR /workspace

EXPOSE 22

HEALTHCHECK --interval=2s --timeout=2s --start-period=1s --retries=15 \
    CMD nc -z 127.0.0.1 22

ENTRYPOINT ["/usr/local/bin/agent-harness-entrypoint.sh"]

# ---
# Agent CLI targets. Versions were checked against the live npm registry.

FROM base AS claude-code
ARG CLAUDE_CODE_VERSION=2.1.341
ENV ANTHROPIC_BASE_URL=http://shaper:8080 \
    ANTHROPIC_API_KEY=test-key \
    ANTHROPIC_AUTH_TOKEN=test-key \
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 \
    CLAUDE_CODE_DISABLE_FEATURE_FLAGS=1 \
    DISABLE_TELEMETRY=1 \
    DISABLE_AUTOUPDATER=1 \
    DO_NOT_TRACK=1
RUN set -eu; \
    AUTHORIZED=1 bun-install --bun -p "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    claude --version
COPY --chown=agent:agent --chmod=0600 <<'CLAUDE_JSON_EOF' /home/agent/.claude.json
{"hasCompletedOnboarding": true, "projects": {"/workspace": {"hasTrustDialogAccepted": true}}}
CLAUDE_JSON_EOF
COPY --chown=agent:agent --chmod=0600 <<'CLAUDE_SETTINGS_EOF' /home/agent/.claude/settings.json
{"apiKeyHelper": "echo test-key"}
CLAUDE_SETTINGS_EOF

FROM base AS codex
ARG CODEX_VERSION=0.176.0
ENV OPENAI_API_KEY=test-key
RUN set -eu; \
    bun-install --bun -p "@openai/codex@${CODEX_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    codex --version
COPY --chown=agent:agent --chmod=0600 <<'CODEX_CONFIG_EOF' /home/agent/.codex/config.toml
model_provider = "shaper"

[model_providers.shaper]
name = "shaper"
base_url = "http://shaper:8080/v1"
env_key = "OPENAI_API_KEY"
wire_api = "responses"
supports_websockets = false

[analytics]
enabled = false
CODEX_CONFIG_EOF

FROM base AS gemini-cli
ARG GEMINI_CLI_VERSION=0.73.0
ENV GOOGLE_GEMINI_BASE_URL=http://shaper:8080 \
    GEMINI_API_KEY=test-key
RUN set -eu; \
    bun-install --bun -p "@google/gemini-cli@${GEMINI_CLI_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    gemini --version
COPY --chown=agent:agent --chmod=0600 <<'GEMINI_SETTINGS_EOF' /home/agent/.gemini/settings.json
{"security": {"auth": {"selectedType": "gemini-api-key"}}, "telemetry": {"enabled": false}, "general": {"checkpointing": {"enabled": false}, "previewFeatures": false}, "ui": {"autoUpdate": false, "checkForUpdates": false}, "updateCheck": false}
GEMINI_SETTINGS_EOF
COPY --chown=agent:agent --chmod=0600 <<'GEMINI_TRUST_EOF' /home/agent/.gemini/trustedFolders.json
{"/workspace": "TRUST_FOLDER"}
GEMINI_TRUST_EOF

FROM base AS opencode
ARG OPENCODE_V2_VERSION=2.5.1
ENV OPENCODE_DISABLE_AUTOUPDATE=1 \
    OPENCODE_DISABLE_MODELS_FETCH=1 \
    OPENCODE_DISABLE_SHARE=1 \
    OPENCODE_DISABLE_TELEMETRY=1
RUN set -eu; \
    bun-install --bun --trust @opencode/cli -p "@opencode/cli@${OPENCODE_V2_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    opencode --version
COPY --chown=agent:agent --chmod=0600 <<'OPENCODE_CONFIG_EOF' /home/agent/.config/opencode/opencode.json
{
  "$schema": "https://opencode.ai/config.json",
  "autoupdate": false,
  "share": "disabled",
  "model": "shaper-messages/model-opencode-messages",
  "provider": {
    "shaper-messages": {
      "npm": "@ai-sdk/anthropic",
      "name": "shaper messages",
      "options": {"baseURL": "http://shaper:8080/opencode-messages/v1", "apiKey": "test-key"},
      "models": {"model-opencode-messages": {"name": "simulated"}}
    },
    "shaper-responses": {
      "npm": "@ai-sdk/openai",
      "name": "shaper responses",
      "options": {"baseURL": "http://shaper:8080/opencode-responses/v1", "apiKey": "test-key"},
      "models": {"model-opencode-responses": {"name": "simulated"}}
    },
    "shaper-messages-responses": {
      "npm": "@ai-sdk/anthropic",
      "name": "shaper messages to responses",
      "options": {"baseURL": "http://shaper:8080/opencode-responses/v1", "apiKey": "test-key"},
      "models": {"model-opencode-responses": {"name": "simulated"}}
    },
    "shaper-messages-chat": {
      "npm": "@ai-sdk/anthropic",
      "name": "shaper messages to chat",
      "options": {"baseURL": "http://shaper:8080/opencode-chat/v1", "apiKey": "test-key"},
      "models": {"model-opencode-chat": {"name": "simulated"}}
    },
    "shaper-messages-gemini": {
      "npm": "@ai-sdk/anthropic",
      "name": "shaper messages to gemini",
      "options": {"baseURL": "http://shaper:8080/opencode-gemini/v1", "apiKey": "test-key"},
      "models": {"model-opencode-gemini": {"name": "simulated"}}
    },
    "shaper-openai-messages": {
      "npm": "@ai-sdk/openai",
      "name": "shaper openai to messages",
      "options": {"baseURL": "http://shaper:8080/opencode-messages/v1", "apiKey": "test-key"},
      "models": {"model-opencode-messages": {"name": "simulated"}}
    },
    "shaper-gemini": {
      "npm": "@ai-sdk/google",
      "name": "shaper gemini",
      "options": {"baseURL": "http://shaper:8080/opencode-gemini/v1beta", "apiKey": "test-key"},
      "models": {"model-opencode-gemini": {"name": "simulated"}}
    },
    "shaper-chat": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "shaper chat",
      "options": {"baseURL": "http://shaper:8080/opencode-chat/v1", "apiKey": "test-key"},
      "models": {"model-opencode-chat": {"name": "simulated"}}
    }
  }
}
OPENCODE_CONFIG_EOF

FROM base AS opencode-v1
ARG OPENCODE_V1_VERSION=1.19.6
ENV OPENCODE_DISABLE_AUTOUPDATE=1 \
    OPENCODE_DISABLE_MODELS_FETCH=1 \
    OPENCODE_DISABLE_SHARE=1 \
    OPENCODE_DISABLE_TELEMETRY=1
RUN set -eu; \
    bun-install --bun -p "opencode-ai@${OPENCODE_V1_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    opencode --version
COPY --chown=agent:agent --chmod=0600 <<'OPENCODE_V1_CONFIG_EOF' /home/agent/.config/opencode/opencode.json
{
  "$schema": "https://opencode.ai/config.json",
  "autoupdate": false,
  "share": "disabled",
  "provider": {
    "shaper-messages": {
      "npm": "@ai-sdk/anthropic",
      "name": "shaper messages",
      "options": {"baseURL": "http://shaper:8080/opencode-v1-messages/v1", "apiKey": "test-key"},
      "models": {"model-opencode-v1-messages": {"name": "simulated"}}
    },
    "shaper-responses": {
      "npm": "@ai-sdk/openai",
      "name": "shaper responses",
      "options": {"baseURL": "http://shaper:8080/opencode-v1-responses/v1", "apiKey": "test-key"},
      "models": {"model-opencode-v1-responses": {"name": "simulated"}}
    },
    "shaper-chat": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "shaper chat",
      "options": {"baseURL": "http://shaper:8080/opencode-v1-chat/v1", "apiKey": "test-key"},
      "models": {"model-opencode-v1-chat": {"name": "simulated"}}
    },
    "shaper-responses-chat": {
      "npm": "@ai-sdk/openai",
      "name": "shaper responses to chat",
      "options": {"baseURL": "http://shaper:8080/opencode-v1-chat/v1", "apiKey": "test-key"},
      "models": {"model-opencode-v1-chat": {"name": "simulated"}}
    }
  }
}
OPENCODE_V1_CONFIG_EOF

# Copilot's native binary aborts on musl under Bun (Node-API symbols), and its
# documented runtime is Node.js 22+, so this target uses the glibc base.
FROM base-glibc AS copilot
ARG COPILOT_VERSION=1.0.124
ENV COPILOT_DISABLE_TELEMETRY=1
RUN set -eu; \
    bun-install --bun -p "@github/copilot@${COPILOT_VERSION}" || npm install -g "@github/copilot@${COPILOT_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin /usr/local/lib/node_modules; \
    copilot --version

# ---
# Extended BYOK agent targets. Versions were checked against their live
# registries before pinning.

FROM base-glibc AS base-glibc-python
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends python3 python3-venv; \
    rm -rf /var/lib/apt/lists/*

FROM base AS pi
ARG PI_VERSION=1.9.0
RUN set -eu; \
    bun-install --bun -p "@earendil-works/pi-coding-agent@${PI_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    mkdir -p /home/agent/.pi/agent; \
    chown -R agent:agent /home/agent/.pi; \
    pi --version
# One provider per client dialect; each points at a shaper mount for a
# different upstream dialect (base URLs match the bundled provider defaults).
COPY --chown=agent:agent --chmod=0600 <<'PI_MODELS_EOF' /home/agent/.pi/agent/models.json
{
  "providers": {
    "pi-messages": {
      "name": "pi messages",
      "baseUrl": "http://shaper:8080/pi-gemini",
      "apiKey": "test-key",
      "api": "anthropic-messages",
      "models": [{"id": "model-pi-gemini", "name": "simulated", "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0}}]
    },
    "pi-responses": {
      "name": "pi responses",
      "baseUrl": "http://shaper:8080/pi-interactions/v1",
      "apiKey": "test-key",
      "api": "openai-responses",
      "models": [{"id": "model-pi-interactions", "name": "simulated", "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0}}]
    },
    "pi-gemini": {
      "name": "pi gemini",
      "baseUrl": "http://shaper:8080/pi-messages/v1beta",
      "apiKey": "test-key",
      "api": "google-generative-ai",
      "models": [{"id": "model-pi-messages", "name": "simulated", "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0}}]
    },
    "pi-chat": {
      "name": "pi chat",
      "baseUrl": "http://shaper:8080/pi-chat/v1",
      "apiKey": "test-key",
      "api": "openai-completions",
      "models": [{"id": "model-pi-chat", "name": "simulated", "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0}}]
    }
  }
}
PI_MODELS_EOF
COPY --chown=agent:agent --chmod=0600 <<'PI_SETTINGS_EOF' /home/agent/.pi/agent/settings.json
{"enableAnalytics": false}
PI_SETTINGS_EOF

# OBSERVED: droid's native binary is glibc-linked (its ELF interpreter is
# /lib/ld-linux-aarch64.so.1, absent on musl), so this target uses base-glibc.
FROM base-glibc AS droid
ARG DROID_VERSION=1.31.0
RUN set -eu; \
    bun-install --bun --trust droid -p "droid@${DROID_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin /usr/local/lib/node_modules; \
    droid --version
# The anthropic provider takes a bare host (droid appends /v1/messages); the
# openai and generic-chat-completion-api providers take a URL ending in /v1
# (they send Responses and Chat Completions respectively).
COPY --chown=agent:agent --chmod=0600 <<'DROID_SETTINGS_EOF' /home/agent/.factory/settings.json
{
  "customModels": [
    {"model": "model-droid-responses", "displayName": "shaper responses", "baseUrl": "http://shaper:8080/droid-responses", "apiKey": "test-key", "provider": "anthropic", "maxOutputTokens": 1024},
    {"model": "model-droid-gemini", "displayName": "shaper gemini", "baseUrl": "http://shaper:8080/droid-gemini", "apiKey": "test-key", "provider": "anthropic", "maxOutputTokens": 1024},
    {"model": "model-droid-chat", "displayName": "shaper chat", "baseUrl": "http://shaper:8080/droid-chat", "apiKey": "test-key", "provider": "anthropic", "maxOutputTokens": 1024},
    {"model": "model-droid-messages", "displayName": "shaper messages", "baseUrl": "http://shaper:8080/droid-messages/v1", "apiKey": "test-key", "provider": "openai", "maxOutputTokens": 1024},
    {"model": "model-droid-interactions", "displayName": "shaper interactions", "baseUrl": "http://shaper:8080/droid-interactions/v1", "apiKey": "test-key", "provider": "openai", "maxOutputTokens": 1024},
    {"model": "model-droid-chat-native", "displayName": "shaper chat native", "baseUrl": "http://shaper:8080/droid-chat/v1", "apiKey": "test-key", "provider": "generic-chat-completion-api", "maxOutputTokens": 1024}
  ]
}
DROID_SETTINGS_EOF

# OBSERVED: cline's native binary is glibc-linked, so this target uses base-glibc.
FROM base-glibc AS cline
ARG CLINE_VERSION=3.0.76
RUN set -eu; \
    bun-install --bun --trust cline -p "cline@${CLINE_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin /usr/local/lib/node_modules; \
    mkdir -p /home/agent/.cline-gemini/data/settings /home/agent/.cline-interactions/data/settings /home/agent/.cline-chat/data/settings; \
    chown -R agent:agent /home/agent/.cline-gemini /home/agent/.cline-interactions /home/agent/.cline-chat; \
    cline --version
# One isolated config directory per direction: the anthropic provider accepts
# a base URL only in providers.json (the CLI refuses -b for it), and its SDK
# appends /messages to a base URL that ends in /v1.
COPY --chown=agent:agent --chmod=0600 <<'CLINE_GEMINI_EOF' /home/agent/.cline-gemini/data/settings/providers.json
{"version": 1, "lastUsedProvider": "anthropic", "modes": {}, "providers": {"anthropic": {"settings": {"provider": "anthropic", "apiKey": "test-key", "model": "model-cline-gemini", "baseUrl": "http://shaper:8080/cline-gemini/v1"}, "updatedAt": "2026-12-11T00:00:00.000Z", "tokenSource": "manual"}}}
CLINE_GEMINI_EOF
COPY --chown=agent:agent --chmod=0600 <<'CLINE_INTERACTIONS_EOF' /home/agent/.cline-interactions/data/settings/providers.json
{"version": 1, "lastUsedProvider": "anthropic", "modes": {}, "providers": {"anthropic": {"settings": {"provider": "anthropic", "apiKey": "test-key", "model": "model-cline-interactions", "baseUrl": "http://shaper:8080/cline-interactions/v1"}, "updatedAt": "2026-12-11T00:00:00.000Z", "tokenSource": "manual"}}}
CLINE_INTERACTIONS_EOF
COPY --chown=agent:agent --chmod=0600 <<'CLINE_CHAT_EOF' /home/agent/.cline-chat/data/settings/providers.json
{"version": 1, "lastUsedProvider": "openai-compatible", "modes": {}, "providers": {"openai-compatible": {"settings": {"provider": "openai-compatible", "apiKey": "test-key", "model": "model-cline-chat", "baseUrl": "http://shaper:8080/cline-chat/v1"}, "updatedAt": "2026-12-11T00:00:00.000Z", "tokenSource": "manual"}}}
CLINE_CHAT_EOF

FROM base AS kilo
ARG KILO_VERSION=7.8.40
RUN set -eu; \
    bun-install --bun -p "@kilocode/cli@${KILO_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    rm -rf /home/agent/.config/opencode; \
    mkdir -p /home/agent/.config/kilo; \
    chown agent:agent /home/agent/.config/kilo; \
    { kilo --version || kilocode --version; }
# One provider per client dialect; each points at a shaper mount for a
# different upstream dialect. The Anthropic and OpenAI-compatible SDKs append
# their path to a base URL that already ends in /v1 (Google: /v1beta).
COPY --chown=agent:agent --chmod=0600 <<'KILO_CONFIG_EOF' /home/agent/.config/kilo/kilo.json
{
  "$schema": "https://app.kilo.ai/config.json",
  "provider": {
    "kilo-messages": {
      "npm": "@ai-sdk/anthropic",
      "name": "kilo messages",
      "options": {"baseURL": "http://shaper:8080/kilo-responses/v1", "apiKey": "test-key"},
      "models": {"model-kilo-responses": {"name": "simulated"}}
    },
    "kilo-messages-chat": {
      "npm": "@ai-sdk/anthropic",
      "name": "kilo messages to chat",
      "options": {"baseURL": "http://shaper:8080/kilo-chat/v1", "apiKey": "test-key"},
      "models": {"model-kilo-chat": {"name": "simulated"}}
    },
    "kilo-gemini": {
      "npm": "@ai-sdk/google",
      "name": "kilo gemini",
      "options": {"baseURL": "http://shaper:8080/kilo-messages/v1beta", "apiKey": "test-key"},
      "models": {"model-kilo-messages": {"name": "simulated"}}
    },
    "kilo-chat": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "kilo chat",
      "options": {"baseURL": "http://shaper:8080/kilo-chat/v1", "apiKey": "test-key"},
      "models": {"model-kilo-chat": {"name": "simulated"}}
    }
  }
}
KILO_CONFIG_EOF

FROM base AS qwen-code
ARG QWEN_CODE_VERSION=0.29.9
RUN set -eu; \
    bun-install --bun -p "@qwen-code/qwen-code@${QWEN_CODE_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    qwen --version

FROM base AS crush
ARG CRUSH_VERSION=1.0.0
RUN set -eu; \
    bun-install --bun -p "@charmland/crush@${CRUSH_VERSION}"; \
    chmod -R a+rX /usr/local/bun /usr/local/bin; \
    mkdir -p /home/agent/.config/crush; \
    chown agent:agent /home/agent/.config/crush; \
    crush --version
# Crush speaks Anthropic Messages (`type: anthropic`) and OpenAI-compatible
# Chat Completions (`type: openai-compat`); both append their path to a base
# URL that already ends in /v1.
COPY --chown=agent:agent --chmod=0600 <<'CRUSH_CONFIG_EOF' /home/agent/.config/crush/crush.json
{
  "default_large_model_id": "shaper-messages/model-crush-interactions",
  "default_small_model_id": "shaper-messages/model-crush-interactions",
  "providers": {
    "shaper-messages": {
      "type": "anthropic",
      "base_url": "http://shaper:8080/crush-interactions",
      "api_key": "test-key",
      "models": [
        {"id": "model-crush-interactions", "name": "simulated", "context_window": 128000, "default_max_tokens": 1024, "can_reason": true}
      ]
    },
    "shaper-messages-chat": {
      "type": "anthropic",
      "base_url": "http://shaper:8080/crush-chat",
      "api_key": "test-key",
      "models": [
        {"id": "model-crush-chat", "name": "simulated", "context_window": 128000, "default_max_tokens": 1024, "can_reason": true}
      ]
    },
    "shaper-chat": {
      "type": "openai-compat",
      "base_url": "http://shaper:8080/crush-chat/v1",
      "api_key": "test-key",
      "models": [
        {"id": "model-crush-chat", "name": "simulated", "context_window": 128000, "default_max_tokens": 1024, "can_reason": true}
      ]
    }
  }
}
CRUSH_CONFIG_EOF

FROM base AS continue-cli
ARG CONTINUE_VERSION=1.5.47
# Its published package runs under Bun on musl, but the bin symlink breaks
# Bun's relative module resolution, so the bin is a wrapper around the real
# entry point: no Node.js is needed.
RUN set -eu; \
    bun add -g "@continuedev/cli@${CONTINUE_VERSION}"; \
    chmod -R a+rX /usr/local/bun; \
    rm -f /usr/local/bin/cn; \
    printf '#!/bin/sh\nexec /usr/local/bin/bun /usr/local/bun/install/global/node_modules/@continuedev/cli/dist/cn.js "$@"\n' > /usr/local/bin/cn; \
    chmod 0755 /usr/local/bin/cn; \
    mkdir -p /home/agent/.continue; \
    chown agent:agent /home/agent/.continue; \
    cn --version
COPY --chown=agent:agent --chmod=0600 <<'CONTINUE_CONFIG_EOF' /home/agent/.continue/config.yaml
name: shaper
version: 1.0.0
schema: v1
models:
  - name: shaper-chat
    provider: openai
    model: model-continue-cli-chat
    apiBase: http://shaper:8080/continue-cli-chat/v1
    apiKey: test-key
CONTINUE_CONFIG_EOF

FROM base-glibc-python AS aider
ARG AIDER_VERSION=0.86.2
RUN set -eu; \
    python3 -m venv /opt/aider; \
    /opt/aider/bin/pip install --no-cache-dir "aider-chat==${AIDER_VERSION}"; \
    ln -sf /opt/aider/bin/aider /usr/local/bin/aider; \
    aider --version

FROM base-glibc AS goose
ARG GOOSE_VERSION=v1.63.0
ARG GOOSE_ASSET_ARM64=goose-aarch64-unknown-linux-gnu.tar.gz
ARG GOOSE_SHA256_ARM64=7b86555205552bd91c17d5e27c57adff5b4202b88194a177500ab57c5d363958
ARG GOOSE_ASSET_AMD64=goose-x86_64-unknown-linux-gnu.tar.gz
ARG GOOSE_SHA256_AMD64=8d193e48ebb5deb9fe8f1f151b49127d04c7cfa8d174beb9084ab0c7e7f0842e
RUN set -eu; \
    case "$(uname -m)" in \
        aarch64|arm64) asset="${GOOSE_ASSET_ARM64}"; sha="${GOOSE_SHA256_ARM64}" ;; \
        x86_64|amd64) asset="${GOOSE_ASSET_AMD64}"; sha="${GOOSE_SHA256_AMD64}" ;; \
        *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/block/goose/releases/download/${GOOSE_VERSION}/${asset}" -o /tmp/goose.tar.gz; \
    echo "${sha}  /tmp/goose.tar.gz" | sha256sum -c -; \
    mkdir -p /tmp/goose-extract; \
    tar -xzf /tmp/goose.tar.gz -C /tmp/goose-extract; \
    mv /tmp/goose-extract/goose /usr/local/bin/goose; \
    rm -rf /tmp/goose.tar.gz /tmp/goose-extract; \
    chmod 0755 /usr/local/bin/goose; \
    mkdir -p /home/agent/.config/goose; \
    chown agent:agent /home/agent/.config/goose; \
    goose --version
COPY --chown=agent:agent --chmod=0600 <<'GOOSE_CONFIG_EOF' /home/agent/.config/goose/config.yaml
GOOSE_DISABLE_KEYRING: true
GOOSE_TELEMETRY_OFF: true
GOOSE_CLI_SHOW_THINKING: true
GOOSE_CONFIG_EOF

