# knowledge-system

Build queryable knowledge from a source tree. All binaries (`bin/cks`, `bin/ckg`, `bin/ckv`, `bin/cks-viewer`) are compiled in Pure Go (`CGO_ENABLED=0`) from the unified CKS v2 kernel:

- **`ckg`** (`./cmd/ckg`) — graph-only mode (`cks --mode=ckg`): parses source across 8 languages + Proto/Solidity into a deterministic SQLite v2 database (`graph_v2.db`) with zero embedder or network calls.
- **`ckv`** (`./cmd/ckv`) — vector-only mode (`cks --mode=ckv`): deterministic INT8/FP32 vector + FTS5/BM25 semantic search over code, documents, and domain knowledge.
- **`cks`** (`./cmd/cks`) — fused orchestrator (`cks --mode=cks`): combines graph, vector, Git history DAG, ontology, and governance behind a single MCP server (`CKX1` compact wire format) and setup/reindex CLI.
- **`cks-viewer`** (`./cmd/cks-viewer`) — standalone Pure-Go dashboard server (or `cks viewer`) over `graph_v2.db`.

An optional CGO Tree-sitter adapter lives in its own isolated submodule under [`adapters/treesitter-cgo/`](adapters/treesitter-cgo/go.mod).

Per-project data lives in `projects/<name>/` packs: policies, domain
knowledge, eval ground truth, dataset parameters. Packs may import engine
code; engines never reference packs, and `scripts/check-boundaries.sh`
enforces it. `projects/stablenet/` is the reference pack and the worked
example below.

## Prerequisites

The first four are toolchain; Ollama is needed to build a vector index;
the source checkout is whatever tree the pack you build indexes.

### Go

`go.mod` declares Go1.25.13 as the minimum. Go uses an already-installed newer compatible toolchain; `GOTOOLCHAIN=auto` can fetch a required newer version when the installed one is too old. A pinned `GOTOOLCHAIN=local` requires the toolchain to be installed explicitly.

The pinned linter requires Go1.26. Whole-module build/lint/race CI uses Go1.26.10, while vector and native installation jobs retain minimum-version coverage:

```sh
go version
GOTOOLCHAIN=go1.26.10 make build
GOTOOLCHAIN=go1.26.10 make lint
```

### Pure-Go build (zero CGO)

The root module builds with `CGO_ENABLED=0` using `modernc.org/sqlite` (no C compiler or system SQLite library required).

### Python 3

Python 3 is used by the documentation contract checks (`make docs-check`), packaging scripts (`scripts/package-host.py`), and knowledge-manager tests (`make manager-test`). Any Python 3.11+ works; macOS ships one, so check before installing:

```sh
python3 --version
# if absent: brew install python@3.12   (or: sudo apt install python3)
```

### Ollama with the qwen3-embedding model

Embeddings for the vector index. Skip this if you only build graph
indexes (`cks setup --skip-vector`).

- **Default**: `qwen3-embedding:0.6b` (native `1024d`, 32K context, ~639MB)
- **Recommended high-precision**: `qwen3-embedding:4b` with Matryoshka `512d` (`--embed-dim 512`, ~2.5GB)

```sh
brew install --cask ollama          # see the caveat below
ollama serve &                      # if not already running
ollama pull qwen3-embedding:0.6b    # default
# optional high-precision tier (use with --model-name qwen3-embedding:4b --embed-dim 512):
# ollama pull qwen3-embedding:4b
```

Use a complete Ollama installation that serves the embedding API. Verify the endpoint and model response below rather than inferring capability from the package name.

Check it answers and returns the expected 1024 dimensions:

```sh
curl -fsS localhost:11434/api/version
curl -fsS localhost:11434/api/embed -d '{"model":"qwen3-embedding:0.6b","input":"x"}' \
  | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["embeddings"][0]))'
# 1024
```

A different endpoint goes in `CKV_OLLAMA_ENDPOINT` (or `--ollama-url`). The
build preflights reachability and model presence, so a missing daemon fails
immediately instead of part-way through an embed run.

### A source checkout for the pack

A pack points at the tree it indexes through the `CKS_CODE_ROOT`
environment variable rather than a committed path, because the path is
per-machine (`projects/<name>/setup.yaml` and
`domain-knowledge/project.yaml` both resolve `code_root` from it). For the
reference pack that tree is a go-stablenet checkout:

```sh
git clone https://github.com/stable-net/go-stablenet.git
export CKS_CODE_ROOT="$PWD/go-stablenet"
```

The variable selects which tree is *read*; where the dataset is *written*
is `--out`'s job.

## Quick start

```sh
# 1. binaries  (`make build` only compiles; `make build-bins` writes bin/{ckg,ckv,cks,cks-viewer})
make build-bins

# 2. dataset — initialize a v2 setup config, then build a versioned dataset
export DATASET=/abs/path/for/the/dataset   # build output = what the server serves
bin/cks init --engine v2 --src "$CKS_CODE_ROOT" --dataset "$DATASET" \
    --config-out setup.yaml --embedder ollama --model-name qwen3-embedding:0.6b
bin/cks setup --config setup.yaml --version auto

# 3. serve over stdio MCP (auto-detects stored embedding model and dimensions)
bin/cks mcp --engine v2 --dataset "$DATASET/current" --embedder auto
```

Every binary here takes GNU-style `--flag` options — consistently, across
all commands and subcommands. Single-dash long flags (`-config`) are
rejected.

Everything binds loopback until you say otherwise, and nothing quietly
narrows a binding you already chose. `gen-config --lan` binds this host's
auto-detected LAN IP; `cks mcp up --lan` binds every interface, which is the
form that survives the host's address changing. Either way the generated
config carries the `allow_remote` opt-in, without which the server refuses
non-local clients even when the socket is reachable.

`--port` names the port at every step and never moves the host with it:
`gen-config` writes it into the config, `cks mcp --port` moves a running
server (keeping the configured host, so a LAN or wildcard deployment stays
reachable), and `cks mcp up --port` pins the port of a single-instance
registry. A registry declaring several instances assigns their ports itself,
so `--port` is refused there rather than silently applied to one of them.
`--http-addr host:port` remains the escape hatch for naming an interface
yourself, is mutually exclusive with `--port`, and does not apply to `up`.

An instance that ends up on loopback says so in the `up` output, because a
supervised deployment usually exists to serve agents on other machines.

MCP tool names are bare `cks.context.*` / `cks.ops.*` by default; a
distribution can stamp its own namespace root at build time with
`make build-bins NAMESPACE=<root>`.

## Building a dataset

`cks setup` builds the dataset in one command: `cks build` writes the
unified `<out>/graph_v2.db` (code graph, vector chunks, symbol↔chunk links and
Git history), then setup verifies the database and stamps
`<out>/v2-manifest.json`. Every build is cold (it parses every file), so the
same command serves first-time setup and refresh.

| Flag | Effect |
|---|---|
| `--engine v2` | dataset engine; `v2` (unified single-DB `<out>/graph_v2.db`) is the default and the only engine. The separate graph + vector engine `v1` was removed, and `--engine v1` (or `engine: v1` in a config) is rejected |
| `--skip-vector` | graph only — skips the embed pass when you want a fast check; unversioned only (refused with `--version`) |
| `--version <name>`, `--version auto` | blue-green: build into `<out>/<version>`, gate it, then swap `<out>/current` atomically |
| `--max-git-commits <n>` | maximum recent Git commits ingested into the v2 knowledge DAG (default 200) |
| `--progress json` | one JSON event per line, for orchestrators |

A `current` swap is not visible to an already-running server, which holds
handles into the dataset it resolved at startup — restart it. The command
prints this reminder after a swap.

The build verifies itself: the database must have an active view generation
and, unless `--skip-vector`, a nonempty knowledge index; with
`--domain-knowledge`, the committed policy/glossary renderings must still match
the domain entries they derive from. A versioned build is also gated before
the swap: SQLite integrity and foreign-key checks on `graph_v2.db`, manifest
agreement, and the pinned source and dataset identity. A build that would
silently ship a smaller or broken index fails instead of exiting zero.

### Unified CKS v2 single-DB workflow (`graph_v2.db`)

`cks setup` builds graph, vector chunks, bidirectional `chunk_symbol_links`,
and Git change history into a single SQLite database (`<out>/graph_v2.db`) with
blue-green promotion (`v2-manifest.json`), in-place incremental refresh, and the
7-tool compact v2 MCP facade:

```sh
# Build unified v2 database directly (offline deterministic hash mode uses --embedder hash)
bin/cks setup --src "$CKS_CODE_ROOT" --out "$DATASET" --version auto \
    --embedder ollama --model-name qwen3-embedding:0.6b

# In-place incremental refresh (preserves quarantined pending_decisions and human-approved decisions)
bin/cks reindex --v2 --src "$CKS_CODE_ROOT" --db "$DATASET/graph_v2.db"

# Serve over stdio MCP (auto-detects stored embedding model and dimensions)
bin/cks mcp --engine v2 --dataset "$DATASET" --embedder auto
```

`cks build` and `cks reindex` start no language server by default
(`--lsp=off`). `--lsp=on` uses installed servers (rust-analyzer, jdtls,
clangd, tsgo or typescript-language-server, pyright) for more precise
edges, launched in an isolated environment with build scripts, project
imports and plugins turned off. Use it only on repositories you trust; see
[graph architecture](docs/graph/ARCHITECTURE.md#language-server-enrichment---lsp).

## Development

```sh
make build test lint      # lint includes the engine-boundary rules and docs-check
```

Evaluation gates run as Pure-Go deterministic test suites:

```sh
go test -count=1 ./eval/golden
go test -count=1 ./eval/ckvgolden/...
```

Architecture, schema, and benchmark detail lives in [`docs/cks-v2/README.md`](docs/cks-v2/README.md),
[`docs/graph/DOC-MAP.md`](docs/graph/DOC-MAP.md), and
[`docs/vector/README.md`](docs/vector/README.md).

## License

AGPL-3.0 — see [LICENSE](LICENSE).

## Current documentation and unfinished scope

Read the [documentation index](docs/README.md) and [remaining work](docs/REMAINING-WORK.md). Source-bound evaluation completion does not establish independent quality improvement or approve deployment. Optional ontology retrieval remains off; release trust/tag/deployment conditions are documented separately.
