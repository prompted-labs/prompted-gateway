# PromptEd Gateway container image.
#
# Design invariants (all inspectable by reading the layer instructions below):
#   * ZERO SECRET BAKE: no COPY/ARG/ENV embeds a real credential. The
#     only artifact copied into the final image is the compiled binary. The
#     client-facing GATEWAY_API_KEYS and the alias table enter ONLY at runtime
#     (env var or mounted file) — never a layer. See the run example at the
#     bottom of this file.
#   * DIGEST-PINNED BASES (part of the supply-chain release gate): both stages
#     pin their base image by immutable sha256 digest, not a floating tag.
#   * NON-ROOT: the final stage runs as the distroless `nonroot` user (uid 65532),
#     never root.
#   * STATIC BUILD: CGO_ENABLED=0 — the module has no cgo dependency, so the
#     binary is fully static and needs no libc in the runtime image. This is what
#     lets the final stage be `distroless/static` (no shell, no package manager,
#     minimal attack surface).
#
# Digests below are real, resolved with `docker buildx imagetools inspect`.
# Re-verify and re-pin them at each release.

# ---- Stage 1: builder -------------------------------------------------------
# golang:1.26.12-bookworm — the go.mod `toolchain go1.26.12` line, which is
# at least the go.mod `go 1.25.0` directive. Pinned by digest (index digest).
FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS builder

WORKDIR /src

# Cache module downloads: copy manifests first, then the source. go.mod/go.sum
# are build inputs, NOT secrets — no credential material lives in them.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Build metadata, stamped at link time to match the Makefile's build/install
# targets. These are non-secret version strings, not credentials.
ARG VERSION=dev
ARG COMMIT=none

# CGO_ENABLED=0 -> fully static binary (no cgo dependency). -trimpath and the
# -w -s ldflags drop local paths and debug symbols for a lean, reproducible image.
RUN CGO_ENABLED=0 GOOS=linux go build \
        -trimpath \
        -ldflags "-w -s -X main.version=${VERSION} -X main.commit=${COMMIT}" \
        -o /out/gateway ./cmd/gateway

# ---- Stage 2: runtime -------------------------------------------------------
# distroless/static-debian12:nonroot — no shell, no package manager, runs as the
# non-root `nonroot` user (uid 65532) by default. Pinned by digest.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:d093aa3e30dbadd3efe1310db061a14da60299baff8450a17fe0ccc514a16639

# The ONLY thing copied into the runtime image is the built binary. No .env, no
# credential JSON, no Codex login file, no secret of any kind.
COPY --from=builder /out/gateway /usr/local/bin/gateway

# Documentation-only default listen port (matches cmd/gateway defaultAddr ":8080";
# override at runtime with GATEWAY_ADDR). EXPOSE embeds no secret.
EXPOSE 8080

ENV GATEWAY_ADDR=0.0.0.0:8080

# The alias table is mounted by the operator at run time (read-only, not writable
# by group or others); a distroless image has no user config directory to default to.
ENV GATEWAY_ALIAS_FILE=/etc/prompted-gateway/aliases.json

# Belt-and-suspenders: the distroless nonroot tag already defaults to uid 65532;
# restate it explicitly so the non-root property survives a base-image change.
USER 65532:65532

ENTRYPOINT ["/usr/local/bin/gateway"]

# ---- Run example (Ollama routes only; nothing secret is baked) ----------------
#
# This image serves Ollama routes only: it holds no Codex login file and a ChatGPT
# alias is refused at startup. Publish on host loopback only, set the Ollama
# address (inside the container, 127.0.0.1 is the container itself, not the
# host), and mount the alias table read-only:
#
#   docker run --rm -p 127.0.0.1:8080:8080 \
#     -e GATEWAY_OLLAMA_BASE_URL=http://host.docker.internal:11434 \
#     -v "$PWD/aliases.json":/etc/prompted-gateway/aliases.json:ro \
#     prompted-gateway:dev
#
# Add -e GATEWAY_API_KEYS="<operator-key>" only if you want Mode 1 client keys.
