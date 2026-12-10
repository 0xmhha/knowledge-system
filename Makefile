.PHONY: all build test test-race sdk-test manager-test vet fmt fmt-check lint tidy clean vuln boundaries docs-check refactoring-check build-bins install-hooks sync-domain-artifacts check-domain-artifacts setup-tool-test golangci

GO ?= go

all: build

# ---------------------------------------------------------------------------
# Whole-module targets. graph/, vector/, system/ share one Go module
# (github.com/0xmhha/knowledge-system), so these operate across all three.
# ---------------------------------------------------------------------------

build:
	$(GO) build ./...

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

# sdk-test: verify zero-CGO compilation of public pkg/ SDK surfaces and run
# standalone external consumer integration tests (TS-01..TS-04) under -race.
sdk-test:
	CGO_ENABLED=0 $(GO) build ./pkg/model ./pkg/identity ./pkg/spi ./pkg/wire ./pkg/trigram ./pkg/security/... ./pkg/store/... ./pkg/analysis/... ./pkg/scope ./pkg/scope/golang ./pkg/frontend/golang ./pkg/frontend/lspbridge ./pkg/frontend/scipbridge ./pkg/frontend/toolchain ./pkg/graph ./pkg/vector ./pkg/cks ./pkg/mcpserver ./pkg/ontology ./pkg/ext ./pkg/ext/rpcplugin
	(cd eval/sdkconsumer && GOWORK=off CGO_ENABLED=0 $(GO) test -count=1 -v ./...)
	(cd eval/sdkconsumer && GOWORK=off $(GO) test -count=1 -race -v ./...)

# Standard-library manager regressions use actual CKS binaries and owned
# mock datasets. Claude Code, paid models and external Python packages are not
# required; actual host/quality evaluations remain separate opt-in evidence.
manager-test: build-bins
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_registration.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_collection.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_review.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_broker.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_update_contract.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_update_inputs.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_source_check.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_update_state.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_update_worker.py
	PYTHONDONTWRITEBYTECODE=1 python3 scripts/test_knowledge_manager_v2.py

vet:
	$(GO) vet ./...

# Retained evaluation inputs are immutable source evidence, not formatting
# targets. Keep the engine testdata roots in scope alongside maintained code.
GO_FORMAT_ROOTS := cmd internal pkg graph vector testdata projects

fmt:
	@find $(GO_FORMAT_ROOTS) -name '*.go' -not -path '*/node_modules/*' -print0 | xargs -0 gofmt -w

fmt-check:
	@drift=$$(find $(GO_FORMAT_ROOTS) -name '*.go' -not -path '*/node_modules/*' -print0 | xargs -0 gofmt -l); \
	if [ -n "$$drift" ]; then \
	    echo "gofmt drift detected — run 'make fmt' before commit:"; \
	    echo "$$drift"; \
	    exit 1; \
	fi

lint: fmt-check vet golangci boundaries docs-check

# golangci: the default linter set (errcheck, govet, ineffassign, staticcheck,
# unused) under .golangci.yml. Pinned so local and CI runs agree; set
# GOLANGCI_LINT=golangci-lint to use an installed binary instead.
GOLANGCI_VERSION ?= v2.14.0
GOLANGCI_LINT ?= $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
golangci:
	$(GOLANGCI_LINT) run --timeout 15m ./...

# boundaries: cross-engine isolation and 5-layer architecture fitness gates
# (scripts/check-boundaries.sh + AST-based cmd/archlint enforcing AF-01..AF-09).
boundaries:
	@./scripts/check-boundaries.sh
	@$(GO) run ./cmd/archlint --root . --strict-metrics

# docs-check: the documentation must teach commands the binaries accept.
# Ground truth is a --help walk of bin/{ckg,ckv,cks}, so the binaries have to
# exist; build-bins is cheap when they are already current.
docs-check: build-bins
	@python3 ./scripts/test_documentation_contract.py
	@python3 ./scripts/test_package_notice_recipe.py
	@python3 ./scripts/check-docs.py

# setup-tool-test: unit tests for tools/setup (ks-setup), plus an end-to-end
# run with the mock embedder against the binaries in bin/.
setup-tool-test: build-bins
	KS_SETUP_E2E=1 python3 -m unittest discover -s tools/setup/tests

# Run before recording a completed follow-up refactoring stage. This verifies
# committed acceptance evidence and the latest source/input binding.
refactoring-check:
	@python3 ./scripts/check-refactoring-progress.py

tidy:
	$(GO) mod tidy

# install-hooks: opt-in helper that points git at .githooks/ so the
# pre-commit script (gofmt drift gate, delegates to `make fmt-check`)
# runs locally. Idempotent — re-running is safe. Not auto-installed:
# hooks are per-clone config and some operators use IDE-side commit
# flows that already cover formatting.
install-hooks:
	@git config core.hooksPath .githooks
	@echo "git hooks path set to .githooks (pre-commit will run fmt-check)"

# build-bins: the three engine binaries — ckg, ckv, cks — each hosting its
# engine-side MCP server (`ckg mcp`, `ckv mcp`, `cks mcp`). Deployments can
# stamp a tool-namespace root at build time, e.g.:
#   make build-bins NAMESPACE=stablenet_knowledge
NAMESPACE ?=
NS_LDFLAGS = $(if $(NAMESPACE),-ldflags "-X github.com/0xmhha/knowledge-system/pkg/mcp.BuildRoot=$(NAMESPACE)",)
build-bins:
	@mkdir -p bin
	$(GO) build $(NS_LDFLAGS) -o bin/ckg ./cmd/graph
	$(GO) build $(NS_LDFLAGS) -o bin/ckv ./cmd/vector
	$(GO) build $(NS_LDFLAGS) -o bin/cks ./cmd/cks

# vuln: scan for known vulnerabilities reachable from this module's code.
# Note: the Go vulnerability DB covers Go-level advisories; CVEs in C code
# embedded by cgo dependencies (e.g. bundled sqlite amalgamations) are not
# visible to this scan and need separate tracking.
vuln:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

clean:
	rm -rf graph/bin vector/bin system/bin

# ---------------------------------------------------------------------------
# Specialized targets (eval, viewer, model-fetch, dataset builds, ...) carry
# engine-specific assumptions (Node/Next.js viewer, ONNX model downloads,
# corpus paths, Ollama) and stay in the per-engine Makefiles. Run them via:
#
#   make -C graph  <target>
#   make -C vector <target>
#   make -C system <target>
#
# Paths inside those Makefiles are relative to their own directory and remain
# valid after the consolidation.
# ---------------------------------------------------------------------------

# sync-domain-artifacts: refresh the committed renderings of the domain
# entries. The dataset build derives these per run and uses the fresh copy;
# the committed ones exist so governance and vocabulary changes show up as a
# reviewable diff when an entry changes. Run after editing entries/.
DOMAIN_PACK ?= projects/stablenet
sync-domain-artifacts: build-bins
	./bin/cks domain sync --project $(DOMAIN_PACK)/domain-knowledge \
	    --ckg-out $(DOMAIN_PACK)/policies/graph.yaml \
	    --ckv-out /dev/null
	./bin/cks domain glossary-gen --project $(DOMAIN_PACK)/domain-knowledge \
	    --out $(DOMAIN_PACK)/domain-knowledge/glossary.yaml

# check-domain-artifacts: fail when the committed renderings no longer match
# the entries they come from. Both files went months out of date because
# nothing regenerated them and nothing noticed.
check-domain-artifacts: sync-domain-artifacts
	@if ! git diff --quiet -- $(DOMAIN_PACK)/policies/graph.yaml \
	    $(DOMAIN_PACK)/domain-knowledge/glossary.yaml; then \
	    echo "domain artifacts are stale — run 'make sync-domain-artifacts' and commit:" >&2; \
	    git --no-pager diff --stat -- $(DOMAIN_PACK)/policies/graph.yaml \
	        $(DOMAIN_PACK)/domain-knowledge/glossary.yaml >&2; \
	    exit 1; \
	fi
	@echo "domain artifacts match their entries"
