# syntax=docker/dockerfile:1
#
# Real llama.cpp engine for the slow integration suite. The GGUF is fetched
# once at build time (the only network use, with a pinned SHA-256) and cached
# by the Docker build cache; runtime is fully offline.
FROM ghcr.io/ggml-org/llama.cpp:server-b13151

# Qwen3 0.6B instruct, Q4_K_M: ~400 MB, reasoning-capable, embedded Jinja chat
# template that emits  thinking spans.
ARG GGUF_URL=https://huggingface.co/unsloth/Qwen3-0.6B-GGUF/resolve/main/Qwen3-0.6B-Q4_K_M.gguf
ARG GGUF_SHA256=ac2d97712095a558e31573f62f466a3f9d93990898b0ec79d7c974c1780d524a

RUN mkdir -p /models \
    && curl -fsSL "$GGUF_URL" -o /models/model.gguf \
    && echo "$GGUF_SHA256  /models/model.gguf" | sha256sum -c -

CMD ["--model", "/models/model.gguf", "--host", "0.0.0.0", "--port", "8081", "--jinja", "--ctx-size", "4096", "--threads", "2", "--seed", "42"]
