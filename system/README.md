# code-knowledge-system (cks)

> The three engines (ckg · ckv · cks) now live in one module — the
> [`knowledge-system`](https://github.com/0xmhha/knowledge-system) monorepo.
> "ckg"/"ckv"/"cks" name the engines, not separate repositories.

Composes the graph (ckg) and vector (ckv) engines into a token-budgeted,
sanitized `EvidencePack` and exposes it through MCP for upper layers
(coding agent, external LLM clients).

## Status

Wired. cks composes ckv (vector/meaning) and ckg (graph/keyword) **in-process**
and exposes the agent-facing MCP surface (`cks.context.*`, `cks.ops.*`, and `cks.semantic.*`) over stdio
or loopback HTTP. The authoritative tool list is the golden schema
`internal/system/mcp/testdata/agent-mcp.schema.json`.

`cks.context.review_function` reviews one function the way a reader would: its
signature and data in/out, internal logic, and production callers back to entry
points (including interface dispatch, goroutines, channels and locks). Commits and
PRs that changed the function, and the tests that call it, come back in separate
sections, so history and test code never flood the code view. It needs a graph built with
schema 1.24 or later; older datasets answer `requires_reindex`.
Unconfigured development backends have an explicit degraded/dummy state. A configured real backend failure is not an implicit permission to substitute dummy results; inspect health and actionable startup errors.

Read the [ontology MCP guide](./docs/ontology-mcp.md) for readiness, meaning lookup,
requirement trace and bounded v2 explanations. Readiness and completed evaluation
records do not certify independent quality; ontology retrieval remains opt-in.

## Components

Everything ships in the single `cks` binary (`cmd/cks`); each row is a
subcommand.

| Subcommand | Purpose |
|---|---|
| `cks mcp` | MCP server (stdio or HTTP) — exposes v1 `cks.context.*`/`cks.ops.*`/`cks.semantic.*` or v2 7-tool facade (`--engine v2`) |
| `cks agent` | Coding agent CLI — vibe prompt → LLM-ready evidence markdown |
| `cks eval` | Evaluation harness — scenario runs, metric collection |
| `cks eval-gate` | Baseline drift gate (CI) |
| `cks setup` | Dataset build orchestrator (v1 graph → vector → verify, or v2 unified `graph_v2.db` via `--engine v2`) |
| `cks reindex` | In-place incremental refresh for unified CKS v2 `graph_v2.db` (`--v2`) |
| `cks filelist` | Build-scope file-list derivation |
| `cks viewer` | Unified graph+vector dashboard (spawns `ckg api`) |
| `cks domain glossary-gen` | Build the alias glossary that feeds the vocab resolver |
| `cks domain sync` | Derive ckv/ckg policy views from verified domain entries |
| `cks domain export` | Render verified entries → markdown corpus for `ckv build --docs` |
| `cks domain verify` | Promote one entry to verified (schema + anchor checks) |
| `cks domain check` | Cross-check domain-entry inventory vs coverage |
| `cks domain anchors` | Re-stamp entry code anchors against current HEAD |
| `cks domain worksheet` | Draft/needs_verification → verified promotion worksheet |

### Quick invocations

```bash
# domain toolchain — --project is shared by the whole group
cks domain sync         --project projects/stablenet/domain-knowledge --ckg-out /tmp/policy.yaml --ckv-out /dev/null
cks domain glossary-gen --project projects/stablenet/domain-knowledge --out /tmp/glossary.yaml
cks domain export       --project projects/stablenet/domain-knowledge --out /tmp/corpus
cks domain check        --project projects/stablenet/domain-knowledge
cks domain worksheet    --project projects/stablenet/domain-knowledge
cks domain anchors      --project projects/stablenet/domain-knowledge --graph <dataset>/graph/graph.db --check
cks domain verify       --project projects/stablenet/domain-knowledge --entry <id> --by <reviewer>

# agent + eval
cks agent --prompt "find where Login validates input" --config cks.yaml
cks eval  --scenarios system/eval/scenarios/ --config cks.yaml --output /tmp/report.json
cks eval-gate --baseline graph/eval/baseline --latest graph/eval/results/latest

# client registration entry for a running server
cks mcp client-config --config cks.yaml
```

## Architecture

```
external LLM client / coding agent
            │  MCP / HTTP loopback
            ▼
       ┌────────────┐
       │  cks       │  composer: intent → fan-out(ckv+ckg) → RRF
       │  (this     │            → graph 1-hop → token budget
       │   repo)    │            → sanitize → EvidencePack
       └─────┬──────┘
             │
       ┌─────┴─────┐
       ▼           ▼
     ckv         ckg
   (vector)   (graph+BM25)
```

The composition/MCP evidence path does not call an answer-generating LLM. Agent or optional evaluation workflows may invoke external models; embeddings are separate backend calls.

## Build

```
make build         # go build ./...
make test          # go test ./...
make test-short    # go test -short ./...
GOTOOLCHAIN=go1.26.9 make lint # whole-module validation
make fmt           # gofmt -s -w .
make tidy          # go mod tidy
```

## Run as an MCP server

```
make build-bins                                 # -> ./bin/cks  (CGO required: sqlite-vec)
cp policies/cks.yaml.example ./cks.yaml          # edit backend paths / source_root / qwen3-embedding:0.6b / ollama_url
./bin/cks mcp --config ./cks.yaml               # serves stdio by default (v1)
./bin/cks mcp --engine v2 --dataset /abs/v2-ds --embedder auto  # unified CKS v2 single-DB stdio MCP
```

`--config` is optional — omitted, it falls back to `config.Default()` (dummy backends, dev
mode). Real v1 backends activate when `backends.ckv.path` / `backends.ckg.path` point at built
ckv/ckg datasets and a live Ollama serves the `embed_model` (default `qwen3-embedding:0.6b`, 1024-dim; recommended high-precision: `qwen3-embedding:4b` with `--embed-dim 512`). For unified v2 datasets, `--engine v2 --embedder auto` auto-detects the stored embedding model and dimensions from `graph_v2.db` (and resolves `<dataset>/current/graph_v2.db`).

Register it with a client:

```
claude mcp add cks -- /abs/path/bin/cks mcp --config /abs/path/cks.yaml
```

or in a `.mcp.json`:

```json
{ "mcpServers": { "cks": { "command": "/abs/path/bin/cks",
                           "args": ["mcp", "--config", "/abs/path/cks.yaml"] } } }
```

Building the datasets the config points at:

```
cks domain sync …                                # derive ckv/ckg policy views from verified entries
ckv build --src <go-stablenet> --out <ckv-data> --embedder=ollama --model-name=bge-m3
ckg build --src <go-stablenet> --out <ckg-data> --policy-file policies/policy.yaml
```

Once warm, the agent keeps it fresh via `cks.ops.freshness` → `cks.ops.index` (which shells
the same `ckv`/`ckg` builds, forwarding `--policy-file` when `backends.ckg.policy_file` is set).

## Dependencies (wired)

- `github.com/0xmhha/knowledge-system` — graph + BM25 backend (in-process, same module)
- `github.com/0xmhha/knowledge-system` — vector backend (`pkg/vector/ckv`, in-process; sqlite-vec CGO — same module)
- `github.com/mark3labs/mcp-go` — MCP server (v0.56.0)

## Layout

```
cmd/cks/                     the single system-engine binary
├── main.go                  cobra root: mcp / domain / setup / filelist /
│                            viewer / agent / eval / eval-gate
├── mcpcli/                  MCP server + daemon verbs + gen-config/client-config
├── domaincli/               domain toolchain (export, sync, glossary-gen,
│                            verify, check, anchors, worksheet)
├── setupcli/                dataset build orchestrator
├── filelistcli/             build-scope derivation
├── evalgatecli/             baseline drift gate
├── evalcli/                 retrieval-quality eval harness
├── agentcli/                coding-agent CLI (vibe prompt → evidence markdown)
└── viewercli/               unified dashboard (proxies to a spawned ckg api)
pkg/                         public contract (consumed by upper layers)
├── contract/                public types: Citation, EvidencePack, Hit, Neighbor
└── testpath/                test / test-only path classification
internal/
├── ckgclient/               ckg (graph + BM25) client — interface + real + fake
├── ckvclient/               ckv (vector + flow) client — interface + real + fake
├── composer/                pipeline: intent → fan-out(ckv+ckg) → stage2 RRF
│                            → stage3 graph expand → budget → sanitize → pack
│    (subpkgs: intent, stage1, stage2, stage3, budget, sanitize)
├── mcp/                     MCP server: cks.context.* / cks.ops.* tool registration
├── vocab/                   vocabulary bridge (Korean/ambiguous → code keywords) + glossary
├── domainexport/            render a domain-knowledge project → markdown corpus
├── inventory/               load / validate / render the domain-knowledge inventory
├── config/                  runtime config load + defaults
├── embedder/                embedding-backend selection (bge-m3 / ollama)
├── envelope/                request-scoped ids (trace_id / run_id) propagation
├── footprint/               structured performance / decision JSONL events
├── auditlog/                append-only security / decision records
├── observe/                 glue: footprint + auditlog
└── eval/                    retrieval-quality eval harness (internal)
policies/                    cks.yaml.example, sanitization_rules.yaml
eval/                        scenarios/ · scenarios-stablenet/ · scenarios-stablenet-ko/ · ckg-4way/
```
