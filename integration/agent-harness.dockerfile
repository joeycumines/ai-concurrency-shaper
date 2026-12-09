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
    mkdir -p /workspace /home/agent/.ssh /run/agent-ssh /etc/ssh/sshd_config.d; \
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
mkdir -p /run/agent-ssh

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
