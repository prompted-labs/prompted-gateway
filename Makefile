# PromptEd Gateway: developer task runner.
# Anthropic Messages API gateway over Ollama and ChatGPT upstreams (Go).
#
#   make build        # compile the gateway binary into ./bin
#   make test         # run the test suite
#   make test-race    # run the suite under the race detector, uncached
#   make lint         # golangci-lint if present, else gofmt-check + go vet
#   make fmt          # gofmt -w (mutating)
#   make vet          # go vet static checks
#   make check        # fmt-check + lint + vet + test + seal-fuzz + content-scan (CI-style gate)
#   make seal-fuzz    # bounded fuzz run of the ChatGPT reasoning-seal decoder
#   make docker-context-check  # .dockerignore keeps credential files out of the build context
#   make secret-scan  # credential-leak gate over source, build files, docs and testdata
#   make content-scan # stricter credential scan of docs, testdata and example config
#   make supply-chain # release gate: go.sum integrity + govulncheck
#   make run          # build and run the binary
#   make install      # install gateway via `go install`
#   make clean        # remove build artifacts and caches
#   make docker-build # build the digest-pinned, non-root container image
#   make docker-run   # print the Ollama-only container run line

GO      ?= go
BIN_DIR := bin
BINARY  := $(BIN_DIR)/gateway
PKG     := ./cmd/gateway

# gofmt scope. `gofmt -l .` / `gofmt -w .` walk every directory, so the `lint`
# fallback, `check` and `fmt` act only on this repo's own Go files. GO_OWN_FILES
# prints them NUL-separated: inside the repo's own work tree, the files git knows
# (tracked plus untracked-but-not-ignored, so a new file is checked before
# commit); with no `.git` (Docker build context, tarball) a directory walk that
# skips `.git`. GOFMT_OWN runs gofmt (flag in $(1)) over that list. It
# drops paths that no longer exist (a tracked file deleted but not yet committed)
# and does nothing on an empty list (GNU xargs would otherwise run gofmt with no
# files; BSD would not).
GO_OWN_FILES = { if [ "$$(git rev-parse --show-toplevel 2>/dev/null)" = "$$(pwd -P)" ]; then git ls-files -z --cached --others --exclude-standard -- '*.go'; else find . -name .git -prune -o -type f -name '*.go' -print0; fi; }
GOFMT_OWN    = $(GO_OWN_FILES) | xargs -0 sh -c 'n=$$\#; while [ "$$n" -gt 0 ]; do f=$$1; shift; if [ -f "$$f" ]; then set -- "$$@" "$$f"; fi; n=$$((n-1)); done; [ $$\# -eq 0 ] || gofmt $(1) "$$@"' sh

# govulncheck version used by `make supply-chain`. One exact
# module version, never @latest. Change it here only; ci.yml calls the target.
GOVULNCHECK_VERSION ?= v1.11.0

# Version metadata stamped into the binary at link time. Override VERSION on the
# command line for release builds; COMMIT is derived from the enclosing repo.
VERSION ?= dev
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT)

# Container image coordinates. The Dockerfile pins both base stages by digest and
# runs the final image as a non-root user; VERSION/COMMIT are stamped in as
# non-secret build args (no credential is ever passed as a build arg).
IMAGE ?= prompted-gateway:$(VERSION)
DOCKER ?= docker

# secret-scan target. The gate is Go code in internal/gates (stdlib only): the
# scope, the patterns and the match-level exclusion live there, once, so the
# coverage matrix, the tests and this target cannot drift apart. `make
# secret-scan` runs internal/gates/cmd/secretscan.
#
# SCOPE (internal/gates/secretscan.go, scanSource):
#   * non-test Go under cmd/ and internal/, the build files (Dockerfile,
#     .dockerignore, go.mod, go.sum, README.md) and .github/ workflow files;
#   * .env.example, aliases.example.json, docs/, and testdata/ at every extension
#     and any depth.
#   `*_test.go` files stay out: tests plant synthetic secret shapes on purpose
#   (assembled at run time). `Makefile` itself holds the pattern text.
# EXCLUSION is match-level: a hit is dropped only when the matched value is
# itself a redaction placeholder or carries the synthetic marker. A secret that
# shares a line with a placeholder is still reported.
#
# SECRET_PATTERN is the line-level extended-regex rendering of the same patterns
# (`go run ./internal/gates/cmd/secretscan -print-ere`, with each $ doubled for
# make). It is a case-sensitive superset with no scope or exclusion, for a quick
# `grep -E` over staged lines; the authoritative staged scan is
#   git diff --cached -U0 -- <paths> | go run ./internal/gates/cmd/secretscan -diff
# A test keeps this text equal to the engine's patterns.
SECRET_PATTERN := [e]yJ[A-Za-z0-9_-]{20}|"([a]ccess_token|[r]efresh_token|[i]d_token)"[[:space:]]*:[[:space:]]*"([^"<$$][^"]*)"|([C]hatGPT-Account-ID|[c]hatgpt-account-id)["`]?[[:space:]]*[:,=][[:space:]]*["`][^"`<$$]|(^|[^A-Za-z0-9_-])[s]k-[A-Za-z0-9_-]{20,}|[s]k-ant-oat[0-9]|-----[B]EGIN|[A]KIA[0-9A-Z]{16}|[p]gw1\.chatgpt\.[^[:space:]"<$$]{16,}|"([e]ncrypted_content)"[[:space:]]*:[[:space:]]*"([^"<$$][^"]*)"|[B]earer [^<"]

.DEFAULT_GOAL := help
.PHONY: seal-fuzz help build test test-race lint fmt vet check secret-scan content-scan supply-chain run install clean docker-build docker-context-check docker-run

help:
	@echo "Targets: build test test-race lint fmt vet check seal-fuzz secret-scan content-scan supply-chain run install clean docker-build docker-context-check docker-run help"

build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)

test:
	$(GO) test ./...

# test-race runs the full suite under the race detector with caching disabled
# (-count=1) — the gateway is a concurrent streaming server, so the concurrency
# paths are exercised uncached on every run.
test-race:
	$(GO) test -race -count=1 ./...

# lint prefers golangci-lint. When it is not installed it
# degrades to a non-mutating gofmt check plus `go vet`, so the CI gate stays
# deterministic on hosts without golangci-lint.
lint:
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not found; falling back to gofmt-check + go vet"; \
		unformatted=$$($(call GOFMT_OWN,-l)); \
		if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi; \
		$(GO) vet ./...; \
	fi

fmt:
	@echo "gofmt -w on this repo's own Go files"
	@$(call GOFMT_OWN,-w)

vet:
	$(GO) vet ./...

check: lint vet test seal-fuzz content-scan
	@$(call GOFMT_OWN,-l) | (! grep .) || (echo "run 'make fmt'"; exit 1)

# seal-fuzz is the bounded fuzz run of the seal decoder (the decoder rejects what
# it must and never panics). It is a short, fixed-time run so it can
# sit in `make check`; a failing input is written under the package's testdata/fuzz
# and must be committed with its fix. It reads and dials nothing.
SEAL_FUZZTIME ?= 8s
seal-fuzz:
	$(GO) test -run '^$$' -fuzz '^FuzzDecode$$' -fuzztime $(SEAL_FUZZTIME) ./internal/upstream/chatgpt/seal/

# secret-scan is the standing credential-leak gate over production source, build
# and release config, .env.example, aliases.example.json, docs/ and testdata/
# (see the block above for scope and exclusion). Zero hits is the pass bar; any
# hit fails the target (non-zero exit) so it gates CI (see
# .github/workflows/ci.yml). A hit is reported by file, line, pattern and a masked
# prefix, never the whole value.
secret-scan:
	@$(GO) run ./internal/gates/cmd/secretscan

# content-scan is the standing second credential layer over what the secret scan
# also reads: docs/, testdata/ (any depth), .env.example and aliases.example.json,
# at every extension. It runs internal/gates/cmd/contentscan, which applies the
# stricter content value patterns (bearer tokens, authorization and API-key
# headers, account ids, emails) and the credential-bearing key layer. Zero hits
# is the pass bar; any hit exits non-zero and fails the target (and `make check`,
# and CI). There is no allowance list, no filter and no skip switch.
#
# CONTENT_SCAN_PATHS is for scanning chosen paths instead of the default scope:
#   make content-scan CONTENT_SCAN_PATHS="<path> <path>"
# Empty (the default; the environment cannot set it) scans the default scope.
CONTENT_SCAN_PATHS :=
content-scan:
	@$(GO) run ./internal/gates/cmd/contentscan $(CONTENT_SCAN_PATHS)

# supply-chain is the release gate: go.sum integrity (go mod verify, which
# confirms the local module cache matches go.sum's recorded hashes and catches a
# tampered or corrupted dependency) plus a full-tree vulnerability scan
# (govulncheck, call-graph-aware: it flags only vulnerabilities actually
# reachable from this module's code, not every advisory in the dependency
# closure). This gate blocks release on ANY finding; it does not re-derive the
# Dockerfile base-image digest pins (that needs a live registry query via
# `docker buildx imagetools inspect`). govulncheck is pinned to
# GOVULNCHECK_VERSION: the binary in GOBIN (else GOPATH/bin) is used only if it
# reports exactly that version, otherwise the pinned version is installed there.
# A different govulncheck on PATH is never used, so the pin binds on a host that
# already has another version. The scan result also depends on the Go toolchain
# that runs it: the go.mod `toolchain` line, the ci.yml `go-version` and the
# Dockerfile builder image all name the same patch release; move them together.
supply-chain:
	@echo "supply-chain: go mod verify (go.sum integrity)..."
	$(GO) mod verify
	@GOBIN_DIR="$$($(GO) env GOBIN)"; \
	if [ -z "$$GOBIN_DIR" ]; then GOBIN_DIR="$$($(GO) env GOPATH)/bin"; fi; \
	GOVULNCHECK="$$GOBIN_DIR/govulncheck"; \
	if ! "$$GOVULNCHECK" -version 2>/dev/null | grep -q '^Scanner: govulncheck@$(GOVULNCHECK_VERSION)$$'; then \
		echo "govulncheck $(GOVULNCHECK_VERSION) not installed; installing golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)..."; \
		$(GO) install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION); \
	fi; \
	echo "supply-chain: $$GOVULNCHECK ./... (vulnerability scan, govulncheck $(GOVULNCHECK_VERSION))..."; \
	"$$GOVULNCHECK" ./...

run: build
	./$(BINARY)

install:
	$(GO) install -ldflags "$(LDFLAGS)" $(PKG)

clean:
	rm -rf $(BIN_DIR)
	$(GO) clean -cache -testcache

# docker-build builds the multi-stage image from the digest-pinned Dockerfile.
# VERSION/COMMIT flow in as non-secret build args (stamped into the binary at
# link time). NO credential is ever passed as a build arg; the image holds none
# (see docker-run). No secret is baked into a layer.
docker-build:
	$(DOCKER) build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		-t $(IMAGE) .

# docker-context-check copies the tree to a temp directory, plants
# credential-shaped files at the root and nested, builds a context-listing
# image (FROM scratch, COPY . /ctx, exported to a local directory) and asserts that
# no plant entered the build context while the control files did. It needs a
# Docker daemon; with GATEWAY_REQUIRE_DOCKER=1 (CI) a missing daemon fails the
# check instead of skipping it.
docker-context-check:
	GATEWAY_REQUIRE_DOCKER=1 $(GO) test -count=1 -run '^TestDockerBuildContext$$' ./internal/gates

# docker-run prints the Ollama-only container invocation rather than running it, so
# the target is safe to invoke without a daemon or a secret. The image holds no
# Codex login file and serves Ollama routes only; publish on host loopback only.
docker-run:
	@echo "Ollama-only container run (nothing secret is baked into the image):"
	@echo ""
	@echo "    $(DOCKER) run --rm -p 127.0.0.1:8080:8080 \\"
	@echo "      -e GATEWAY_OLLAMA_BASE_URL=http://host.docker.internal:11434 \\"
	@echo "      -v \"\$$PWD/aliases.json\":/etc/prompted-gateway/aliases.json:ro \\"
	@echo "      $(IMAGE)"
