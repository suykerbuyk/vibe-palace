# Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
# SPDX-License-Identifier: MIT OR Apache-2.0

BINARY  := vp
CMD     := ./cmd/$(BINARY)
PREFIX  ?= $(HOME)/.local

# SURFACE_MAJOR is the release major version: derived from MCPSurfaceVersion,
# never hand-copied. The release.yml CI guard re-derives the same value from a
# pushed tag and refuses a mismatch; this copy is for local `make release`.
SURFACE_MAJOR := $(shell sed -n 's/^const MCPSurfaceVersion int = \([0-9]*\)$$/\1/p' internal/surface/version.go)

# FORMAT_MINOR is the release minor version: derived from RequiredDataFormat,
# mirroring SURFACE_MAJOR's derivation. Local convenience only; release.yml's
# CI guard re-derives the same value from a pushed tag and refuses a mismatch.
FORMAT_MINOR := $(shell sed -n 's/^const RequiredDataFormat int = \([0-9]*\)$$/\1/p' internal/surface/format.go)

# VERSION strips git describe's leading "v" so it matches goreleaser's own
# {{.Version}} convention — left un-stripped, a `make install` binary and a
# goreleaser-built release binary report the same commit's version in two
# different shapes.
#
# The v-strip is a SEPARATE step from the shell fallback, deliberately: a
# `git describe | sed ...` pipeline's exit status is sed's, not git describe's
# (sed succeeds on empty input), so outside a git checkout (a source tarball,
# a Docker COPY without .git) the `|| echo dev` fallback would never fire and
# VERSION would silently become an empty string. Let git describe's own
# success/failure drive the fallback first, then strip a leading v with make's
# own text substitution — a no-op on the literal "dev".
VERSION      ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
VERSION      := $(patsubst v%,%,$(VERSION))

# DIRTY is derived from VERSION, never from a second git invocation. VERSION
# above is the ONE place the working tree is inspected; `git diff --quiet` here
# would be a second derivation that can disagree with the first, which is the
# failure mode that produced this bug (the Makefile computed --dirty and then
# threw it away). If VERSION is overridden from the environment, DIRTY follows
# that override rather than re-deriving behind it.
DIRTY        := $(if $(findstring -dirty,$(VERSION)),true,false)

LDFLAGS      := -X main.version=$(VERSION) \
                -X main.commit=$(shell git rev-parse --short HEAD 2>/dev/null || echo unknown) \
                -X main.dirty=$(DIRTY) \
                -X main.buildDate=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)

.DEFAULT_GOAL := help

##@ General
.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)
	@echo ""
	@echo "Quick start:  make build && make test"

##@ Build
.PHONY: build
build: man ## Build all packages and generate man pages
	go build ./...

# ORT_LIB_DIR is the DIRECTORY holding libtokenizers.a (linked at build time) and
# libonnxruntime.so (dlopen'd at runtime; the runtime dir is set separately by
# VP_ONNX_LIBRARY_PATH). Point it at wherever you fetched the native libs — see
# doc/ort-embedder.md. The Phase 0/1 spike placed them under ~/vp-ort-spike/libs.
ORT_LIB_DIR ?= $(HOME)/vp-ort-spike/libs

.PHONY: build-ort
build-ort: ## Build the OPTIONAL native ONNX-Runtime embedder (CGO, -tags ORT, off by default; see ADR-015)
	@test -f "$(ORT_LIB_DIR)/libtokenizers.a" || { \
		echo "build-ort: libtokenizers.a not found in ORT_LIB_DIR=$(ORT_LIB_DIR)" >&2; \
		echo "  Fetch the native libs (see doc/ort-embedder.md) and set ORT_LIB_DIR." >&2; \
		exit 1; }
	CGO_ENABLED=1 CGO_LDFLAGS="-L$(ORT_LIB_DIR)" \
		go build -tags ORT -ldflags "$(LDFLAGS)" -o $(BINARY)-ort $(CMD)
	@echo "Built ./$(BINARY)-ort — run with VP_EMBEDDER_BACKEND=ort VP_ONNX_LIBRARY_PATH=$(ORT_LIB_DIR)"

.PHONY: vet
vet: ## Run go vet
	go vet ./...

# GO_SOURCES is the formatting gate's file list: every .go file cmd/go would
# compile. The prunes are load-bearing.
#
# 🔴 `find`, NEVER `git ls-files`. ls-files lists only TRACKED files, so a gate
# run before `git add` silently skips the new files just written and reports
# CLEAN BY OMISSION — the standing rule in the project's resume, and a
# formatting gate is exactly where it bites: new files are the ones most likely
# to be unformatted. (`git ls-files --cached --others --exclude-standard` does
# list untracked files, but it also lists third_party and needs a git checkout:
# in a tarball it fails and leaves an empty list.)
#
# The prune is cmd/go's own rule (testutil.GoIgnoredDir): a directory whose name
# begins with "." or "_" is never compiled, so it is never listed. That covers
# .git, .claude, .vp and .wt (a subagent/plan worktree's checked-out copy of this
# module, per ADR-017) and every git-ignored scratch tree an operator or Chair
# checkout accumulates (.chair-scratch, .cache, .vp/tmp) BY CONSTRUCTION, not by
# a hand-list the next scratch directory would escape. Without it the gate
# reports every scratch copy too and, at a few tens of thousands of files,
# overflows the shell's argument limit. An untracked ORDINARY directory is still
# listed. `.?*` does not match the walk root `.`, so the root is never pruned.
# testdata is deliberately NOT pruned: gofmt covers it today.
#
# The third_party prune keeps `make fmt` from ever rewriting a vendored copy:
# third_party/coder-hnsw must stay byte-identical to upstream plus its patch,
# which scripts/check-hnsw-vendor.sh verifies.
GO_SOURCES = $(shell find . \( -name '.?*' -o -name '_*' -o -path ./third_party \) -prune -o -name '*.go' -print)

.PHONY: fmt
fmt: ## Rewrite every Go source in place with gofmt
	@gofmt -w $(GO_SOURCES)

# gofmt -l PRINTS drifted files and exits 0, so a bare `gofmt -l` in CI is a
# reporter, not a gate — which is how a583440 and 076975e landed unformatted and
# sat at HEAD unnoticed. Nothing in this Makefile and nothing in
# .github/workflows ran gofmt at all before this target existed. The non-empty
# check is what turns the report into a failure.
#
# gofmt's own status is a failure too: a syntax error or an unreadable path
# prints to stderr and exits nonzero with nothing on stdout, which the non-empty
# check alone read as clean. And with no file arguments gofmt reads stdin and
# exits 0, so an empty source list (run from the wrong directory) must fail
# rather than pass vacuously.
.PHONY: fmt-check
fmt-check: ## FAIL if any Go source is not gofmt-clean
	@[ -n "$(GO_SOURCES)" ] || { echo "fmt-check: no Go sources found" >&2; exit 1; }; \
	drift="$$(gofmt -l $(GO_SOURCES))" || { echo "fmt-check: gofmt failed" >&2; exit 1; }; \
	if [ -n "$$drift" ]; then \
		echo "gofmt drift — run 'make fmt':" >&2; \
		echo "$$drift" | sed 's/^/  /' >&2; \
		exit 1; \
	fi

##@ Docs
# Resolve every `path:line` citation in doc/ARCHITECTURE.md against the working
# tree (the only doc that carries code citations). Toolchain-only and no
# network, like fmt-check, so it is its own fast target rather than folded into
# a model or -race job. CI runs it as `make arch-cites`.
.PHONY: arch-cites
arch-cites: ## FAIL if doc/ARCHITECTURE.md cites a missing file or a line past EOF
	scripts/check-architecture-citations.sh

##@ Test
# GATE_TMP gives a test run a private TMPDIR and removes it however the run
# ends, a panic, a -timeout or Ctrl-C included (see doc/TESTING.md, *Temp
# files*). It goes in front of the `go test` of `test`, `live-canary` and
# `integration`, which depend on `gatetmp`. It is built first, not `go run`, so
# signals and the exit status reach make untouched. On Windows it only runs the
# command.
GATE_TMP := build/gatetmp

.PHONY: gatetmp
gatetmp: ## Build the temp-directory wrapper the test targets run under
	go build -o $(GATE_TMP) ./internal/testinfra/gatetmp

.PHONY: test
test: build fmt-check vet gatetmp ## Build, fmt-check, vet, then race unit tests (-short, no model download) and the live-vault canary
	# -timeout 20m (not go test's 10m default): internal/storage's -race suite runs
	# ~220s alone but is starved under ./... package-parallelism and can pass 600s,
	# a parallelism-contention edge, not a hang. The ceiling still catches a real hang.
	$(GATE_TMP) go test -race -short -cover -timeout 20m ./...
	@$(MAKE) --no-print-directory live-canary

# The live-vault canaries measure a vault that lives OUTSIDE this module, so `go
# test` cannot observe its contents changing and will serve a CACHED verdict — an
# instrument confidently describing a vault it did not look at. Measured: a
# workflow.md grown 13.5 KB -> 19.5 KB still reported `ok (cached)`. They must run
# uncached or they are not a gate.
#
# It runs LAST in `test`, not as a prerequisite: as a prerequisite a red canary
# aborts make before the unit suite runs at all.
#
# -v IS LOAD-BEARING: `go test` prints a bare `ok` for a package whose tests all
# SKIPPED, so without it a skipped canary is visually identical to a passing one.
.PHONY: live-canary
live-canary: gatetmp ## Run the live-vault bootstrap canary uncached and verbose (SKIP is printed, not hidden)
	$(GATE_TMP) go test -count=1 -v -run TestBootstrapLiveVaultStillRestoresASession ./internal/tools/

# THE ONLY THING THAT RUNS THE DERIVED-GATE RULE. That rule type-checks the whole
# module (go/packages + SSA + a VTA call graph) to derive which commands and tools
# reach a vault-write sink, and it self-skips under -short — but that alone
# isn't why no other CI job runs it: no other job's package set includes
# internal/sourceaudit at all (not just because it passes -short — windows-lock's
# second step does not, for example — but because none of them touch this
# package). So if this target and its CI job go away, the rule runs NOWHERE and
# is green by never looking.
#
# No -run filter: the whole package runs, because a filter is one rename away from
# silently matching nothing. No -race either: this is single-goroutine analysis
# over an immutable source tree, and -race costs ~5x for nothing. The `test`
# target keeps -race for the code that actually has concurrency.
.PHONY: source-audit
source-audit: ## Run the source audit INCLUDING the type-checked derived-gate rule (no -short)
	go test -count=1 ./internal/sourceaudit/

# THE HNSW WRAPPER'S CHECKS THAT `make test` CANNOT RUN, and the CI `hnsw` job's
# entire step (task vector-index-interface-and-coder-hnsw-wrapper):
#   - hnsw-crossbuild: goreleaser builds ./cmd/vp for every target .goreleaser.yml
#     names, so the target list is goreleaser's own, never a copy. It catches the
#     class of break that once hid until a tag: coder/hnsw upstream does not build
#     for windows.
#   - hnsw-vendor: third_party/coder-hnsw is upstream plus vp.patch (networked).
#   - hnsw-slow: the 5k churn recall floor and the 10k tombstone-cost test. They
#     need VP_HNSW_SLOW=1 and run without -race. A -run filter that matched
#     nothing would pass silently, so the target fails unless both tests report
#     PASS by name.
empty :=
space := $(empty) $(empty)
HNSW_SLOW_TESTS := TestHNSWChurnRecallFloor5k TestHNSWTombstoneHeavySearchCost

# hnsw_run_named runs ./internal/search/'s tests named in $(3), anchored, with
# the environment $(1) and the -timeout $(2), never -race. It prints go test's
# output and the wall time, propagates go test's exit code, and fails unless
# every named test printed `--- PASS: <name>`: a -run filter that matched
# nothing, or a test that skipped, cannot pass. $(4) is the target's name.
# Every HNSW test target uses it, so the guard has one copy.
define hnsw_run_named
@start=$$(date +%s); \
out="$$($(1) go test -count=1 -timeout $(2) -v \
	-run '^($(subst $(space),|,$(3)))$$' ./internal/search/ 2>&1)"; rc=$$?; \
printf '%s\n' "$$out"; \
echo "$(4): wall $$(( $$(date +%s) - start )) s"; \
[ $$rc -eq 0 ] || exit $$rc; \
for t in $(3); do \
	printf '%s\n' "$$out" | grep -q -- "--- PASS: $$t " || { \
		echo "$(4): $$t did not report PASS (renamed, skipped or filtered out)" >&2; exit 1; }; \
done
endef

# hnsw_require_env fails the recipe at once, naming the variable, unless every
# variable in $(1) is set and non-empty. $(2) is the target's name.
define hnsw_require_env
@for v in $(1); do \
	[ -n "$$(printenv $$v)" ] || { echo "$(2): $$v is not set; see doc/TESTING.md" >&2; exit 1; }; \
done
endef

.PHONY: hnsw-check hnsw-crossbuild hnsw-vendor hnsw-slow
hnsw-check: hnsw-crossbuild hnsw-vendor hnsw-slow ## The HNSW cross-build, vendored-copy drift check and slow recall/cost tests (CI job `hnsw`)

hnsw-crossbuild: ## Build ./cmd/vp for every goreleaser target (needs goreleaser)
	@command -v goreleaser >/dev/null 2>&1 || { \
		echo "hnsw-crossbuild: goreleaser is not on PATH." >&2; exit 1; }
	goreleaser build --snapshot --clean

hnsw-vendor: ## Verify third_party/coder-hnsw is upstream plus vp.patch (needs network)
	scripts/check-hnsw-vendor.sh

hnsw-slow: ## Run the slow HNSW recall-floor and search-cost tests
	$(call hnsw_run_named,VP_HNSW_SLOW=1,15m,$(HNSW_SLOW_TESTS),hnsw-slow)

# THE HNSW MEASUREMENTS (task
# hnsw-parameters-from-real-vector-recall-and-production-wiring). None is in
# hnsw-check or `make test`; every test is gated on VP_HNSW_MEASURE=1 and runs
# without -race:
#   - hnsw-measure: the asserted 50k clustered recall test with churn, and the
#     10k harness slice. Run by the nightly/dispatch hnsw-measure workflow.
#   - hnsw-measure-real: the asserted recall test on a scratch COPY of a host's
#     embed caches (VP_HNSW_REAL_CACHE, the allow-list file named by
#     VP_HNSW_REAL_ALLOWLIST, and the expected sidecar text in
#     VP_HNSW_REAL_FINGERPRINT). The operator's run; never in CI.
#   - hnsw-measure-grid: the M x ef x n grid on that copy, streamed to
#     VP_HNSW_GRID_OUT and resumable. Hours; the operator's run; never in CI.
HNSW_MEASURE_TESTS := TestHNSWClusteredChurnRecall50k TestHNSWHarnessSlice10k
HNSW_MEASURE_REAL_TESTS := TestHNSWRealVectorRecall
HNSW_MEASURE_GRID_TESTS := TestHNSWMeasureGrid
HNSW_REAL_ENV := VP_HNSW_REAL_CACHE VP_HNSW_REAL_ALLOWLIST VP_HNSW_REAL_FINGERPRINT

.PHONY: hnsw-measure hnsw-measure-real hnsw-measure-grid
hnsw-measure: ## Run the asserted 50k HNSW recall test and the 10k harness slice (nightly CI)
	$(call hnsw_run_named,VP_HNSW_MEASURE=1,30m,$(HNSW_MEASURE_TESTS),hnsw-measure)

hnsw-measure-real: ## Run the asserted HNSW recall test on a copy of real embed caches (operator)
	$(call hnsw_require_env,$(HNSW_REAL_ENV),hnsw-measure-real)
	$(call hnsw_run_named,VP_HNSW_MEASURE=1,2h,$(HNSW_MEASURE_REAL_TESTS),hnsw-measure-real)

hnsw-measure-grid: ## Run the resumable HNSW parameter grid on a copy of real embed caches (operator)
	$(call hnsw_require_env,$(HNSW_REAL_ENV) VP_HNSW_GRID_OUT,hnsw-measure-grid)
	$(call hnsw_run_named,VP_HNSW_MEASURE=1,6h,$(HNSW_MEASURE_GRID_TESTS),hnsw-measure-grid)

.PHONY: test-full
test-full: build vet ## Run full test suite including ONNX integration tests
	go test -count=1 -cover -v ./...

.PHONY: integration
integration: build gatetmp ## Run integration tests only (requires ONNX model)
	$(GATE_TMP) go test -count=1 -run TestIntegration -v ./...

# MODEL_TEST_PKGS is DERIVED, never hand-listed: every package outside
# internal/integration (that tier is `make integration`) with a test file that
# calls the real ONNX constructor, embedder.NewONNX(. A hand list is one new
# model test away from silently not covering it.
#
# 🔴 LPAREN IS LOAD-BEARING. make counts parentheses inside a $(shell ...) call
# literally and a backslash does not escape them, so a bare `NewONNX\(` in the
# pattern is an unterminated call and make stops with exit 2 before the guard
# runs. Do not "fix" it by dropping the paren either: `\bNewONNX\b` also matches
# comments that merely name NewONNX, which pulls internal/tools and cmd/vp into
# a run with neither -short nor -race.
LPAREN := (
MODEL_TEST_PKGS = $(shell grep -rlE '\bNewONNX\$(LPAREN)' --include='*_test.go' internal cmd | grep -v '^internal/integration/' | xargs -rn1 dirname | sort -u | sed 's|^|./|')

# THE ONLY TARGET THAT RUNS THE REAL MODEL OUTSIDE `make integration`, and the
# CI `model` job's entire step. Every real-model test skips under -short, and
# every other CI test job is -short, so without this no CI job loads the model.
#
# No -short: that is what un-skips the model tests. No -race: go-huggingface's
# downloader has a data race that only a -race binary reports, and a cold cache
# downloads here. A fully warm destination (a complete prior download) skips
# hugot.DownloadModel entirely and needs no network; anything cold or partial
# still does and still needs network access.
#
# The empty-set guard fails the target CLOSED if the derivation ever stops
# matching, instead of running `go test` with no packages (which tests the
# current directory) or passing on nothing. -timeout 10m sits under the CI job's
# 15-minute timeout so go's own timeout panic, with its goroutine dump, fires
# first.
#
# -p 1 IS LOAD-BEARING: without it `go test` runs $(MODEL_TEST_PKGS) in
# parallel, and every package shares one on-disk HF cache / .cache/models dir —
# the same cross-process cache race NewONNX's own lock (internal/embedder) was
# built to close, here one level up, across test binaries instead of within
# one. Measured 2026-09-11 against today's 4-package set with a warm cache:
# ~61s real in parallel vs. ~89s real with -p 1 — comfortably under both the
# 10m timeout above and the CI job's 15m budget. That headroom shrinks as
# MODEL_TEST_PKGS grows; re-measure before it gets close.
.PHONY: model-test
model-test: ## Run every test that loads the real ONNX model (no -short, no -race; needs network)
	@test -n "$(MODEL_TEST_PKGS)" || { echo "model-test: derivation found no packages" >&2; exit 1; }
	go test -count=1 -timeout 10m -p 1 $(MODEL_TEST_PKGS)

# THE offline warm-cache regression check for
# warm-model-cache-still-needs-the-network-and-deletes-its-index: a warm
# destination must not dial huggingface.co, and must not delete its own
# cached revision-info file when it can't reach the network. Opt-in, NOT
# wired into `make model-test`, `make integration`, `make test-full`, or any
# CI job by this target — it's for whoever explicitly runs it.
#
# Two phases against a throwaway scratch HOME/XDG_CACHE_HOME/modelCacheDir
# (never the developer's real ~/.cache/huggingface or this project's
# .cache/models):
#   1. network allowed — TestONNXOfflineWarmupPopulateCache does one real
#      download to populate the scratch destination.
#   2. network cut via `unshare -rn` (rootless user+net namespace; `ip link
#      set lo up` brings up loopback inside it) — TestONNXOfflineWarmCache-
#      NeedsNoNetwork asserts NewONNX succeeds near-instantly against the
#      now-warm scratch destination with no route to huggingface.co.
#
# PORTABILITY: `unshare -rn` is Linux-only and needs unprivileged user
# namespaces enabled (CLONE_NEWUSER); it is refused on macOS/Windows
# entirely, and on some hardened/corporate CI images and containers where
# unprivileged user namespaces are disabled or seccomp-blocked. This target
# probes for that capability first and skips (exit 0, not a failure) with an
# explicit message rather than running -short/CI-only or failing flakily.
.PHONY: model-test-offline
model-test-offline: build ## Verify a warm model cache needs no network (opt-in; Linux + unshare -rn only)
	@if ! command -v unshare >/dev/null 2>&1 || ! unshare -rn true 2>/dev/null; then \
		echo "model-test-offline: skipped — unshare -rn unavailable on this host (needs Linux with unprivileged user namespaces enabled)" >&2; \
		exit 0; \
	fi
	@scratch="$$(mktemp -d)"; \
	trap 'rm -rf "$$scratch"' EXIT; \
	dest="$$scratch/dest"; \
	mkdir -p "$$dest" "$$scratch/home/.cache"; \
	echo "model-test-offline: phase 1/2 (network allowed) — warming scratch cache at $$dest"; \
	HOME="$$scratch/home" XDG_CACHE_HOME="$$scratch/home/.cache" VP_OFFLINE_MODEL_CACHE_DIR="$$dest" \
		go test -count=1 -tags offlinewarm -run '^TestONNXOfflineWarmupPopulateCache$$' -v ./internal/embedder/... || exit 1; \
	echo "model-test-offline: phase 2/2 (network isolated via unshare -rn) — verifying no network needed"; \
	unshare -rn bash -c '\
		ip link set lo up && \
		HOME="'"$$scratch"'/home" XDG_CACHE_HOME="'"$$scratch"'/home/.cache" VP_OFFLINE_MODEL_CACHE_DIR="'"$$dest"'" \
		go test -count=1 -tags offlinewarm -run "^TestONNXOfflineWarmCacheNeedsNoNetwork$$" -v ./internal/embedder/...'

.PHONY: cover
cover: ## Generate HTML coverage report (short mode)
	go test -race -short -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

.PHONY: cover-full
cover-full: ## Generate HTML coverage report (full suite)
	go test -count=1 -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

##@ Install
.PHONY: install
install: build ## Build and install binary + man pages to PREFIX (default: ~/.local)
	go build -ldflags "$(LDFLAGS)" -o $(PREFIX)/bin/$(BINARY) $(CMD)
	@mkdir -p $(PREFIX)/share/man/man1
	@cp doc/man/man1/*.1 $(PREFIX)/share/man/man1/

.PHONY: uninstall
uninstall: ## Remove installed binary and man pages from PREFIX
	rm -f $(PREFIX)/bin/$(BINARY)
	rm -f $(PREFIX)/share/man/man1/vp*.1

##@ Release

# GORELEASER_CONTROL is .goreleaser.yml as it stood at v5.0.0, preserved so the
# validator can be proven still capable of rejecting the deprecated archive keys.
# It is NOT hand-written. Restore it from the committed file:
#   git checkout HEAD -- $(GORELEASER_CONTROL)
# NOT with `git show v5.0.0:...`: CI's checkout is shallow and carries no tags,
# so that form fails there with "invalid object name".
GORELEASER_CONTROL := .github/testdata/goreleaser/deprecated-keys.yml

.PHONY: goreleaser-check
goreleaser-check: ## Validate .goreleaser.yml, and prove the validator can still fail
	@command -v goreleaser >/dev/null 2>&1 || { \
		echo "goreleaser-check: goreleaser is not on PATH." >&2; exit 1; }
	@test -f $(GORELEASER_CONTROL) || { \
		echo "goreleaser-check: CONTROL FIXTURE MISSING at $(GORELEASER_CONTROL)." >&2; \
		echo "  Restore it: git checkout HEAD -- $(GORELEASER_CONTROL)" >&2; \
		echo "  (The fixture is .goreleaser.yml as it stood at v5.0.0, but do NOT" >&2; \
		echo "   restore it with 'git show v5.0.0:...' — CI checks out shallow and" >&2; \
		echo "   tagless, so that fails with 'invalid object name' exactly where this" >&2; \
		echo "   message is first read. The committed file is the source of truth.)" >&2; \
		exit 1; }
	@out="$$(goreleaser check $(GORELEASER_CONTROL) 2>&1)"; rc=$$?; \
	clean="$$(printf '%s' "$$out" | sed "s/$$(printf '\033')\[[0-9;]*m//g")"; \
	if [ $$rc -eq 0 ] || ! printf '%s' "$$clean" | grep -qE 'DEPRECATED:[[:space:]]+archives\.format([^[:alnum:]_]|$$)'; then \
		echo "goreleaser-check: NEGATIVE CONTROL DID NOT REJECT THE FIXTURE FOR ITS DEPRECATED KEYS." >&2; \
		echo "  exit=$$rc (want non-zero) and the output must carry a DEPRECATED line for archives.format." >&2; \
		echo "  Either GoReleaser stopped failing on this deprecation, or the fixture changed." >&2; \
		echo "  Do NOT silence this: the check below is no longer trustworthy. If GoReleaser v3" >&2; \
		echo "  has REMOVED the keys, update the fixture to something v3 rejects and say so here." >&2; \
		printf '%s\n' "$$clean" | sed 's/^/  /' >&2; \
		exit 1; \
	fi
	goreleaser check

.PHONY: release
release: ## Tag-based release — build and publish to GitHub Releases
	@case "$(VERSION)" in \
		$(SURFACE_MAJOR).$(FORMAT_MINOR).*) ;; \
		*) echo "refusing release: tag major.minor in VERSION=$(VERSION) disagrees with MCPSurfaceVersion.RequiredDataFormat $(SURFACE_MAJOR).$(FORMAT_MINOR) — cut v$(SURFACE_MAJOR).$(FORMAT_MINOR).y instead" >&2; exit 1 ;; \
	esac
	goreleaser release --clean

.PHONY: snapshot
snapshot: ## Local release dry-run — build release binaries without publishing
	goreleaser release --snapshot --clean

##@ Documentation
.PHONY: man
man: ## Generate man pages from command metadata
	@mkdir -p doc/man/man1
	VP_GEN_MAN=1 go test -run TestGenerateManPages ./cmd/vp/

##@ Clean
.PHONY: clean
clean: ## Remove build artifacts (preserves model cache)
	go clean ./...
	rm -f coverage.out coverage.html
	rm -rf doc/man/

.PHONY: dist-clean
dist-clean: clean ## Remove all artifacts including model cache
	rm -rf .cache/
