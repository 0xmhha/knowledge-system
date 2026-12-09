# CKS v2 Architecture & Schema Contract

> Consolidated architecture reference for the unified single-DB CKS v2 engine (`graph_v2.db`) spanning Hexagonal Core SPI, SQLite v2.5 storage, INT8/FP32 hybrid vector retrieval, approval-gated governance, and the 7-tool compact `CKX1` MCP facade.

---

## 1. Architectural Shift (v1 to v2)

| Legacy v1 Bottleneck | CKS v2 Unified Architecture (`graph_v2.db`) |
|---|---|
| Separate `graph.db` + `vector.db` with 1-way `canonical_id` join | Single pure-Go SQLite v2.5 database (`internal/storage/sqlite/schema_v2.sql`) with bidirectional N:M `chunk_symbol_links` (`defines`, `motivates`, `constrains`, `changes`, `fixes_regression`, `supersedes`, `warns_against`) |
| Statement-node bloat (~76.8% nodes) & duplicated file blobs | Declaration-only `symbols`, compact integer-packed `stmt_facts`, zstd-compressed `file_blobs` (1 row/file), and 3NF `change_requests` / `symbol_changes` history DAG |
| Cold-only rebuilds | Dependency-tracked incremental rebuilds (`file_deps` reverse dirty closure + `view_generations` atomic publication) + unified `cks reindex --v2` |
| High-token `ContentBoth` / verbose JSON MCP payloads | Single-copy `TextContent` with lossless tabular **`CKX1`** wire format (`internal/mcp/wire/ckx1.go`), salience AST elision, and 7-tool compact read-only facade (`<= 3,500 B` tool schema) |
| ASCII-only BM25 & uncalibrated score fusion | Script-boundary + Korean particle + CJK bi-gram tokenizer (`pkg/bm25`), continuous code-switching `alpha(q)`, reference-anchor calibrated fusion, and Dual-Gate Abstention |
| Unverified memory/rationale writes | 3-tier approval-gated governance (`pending_decisions` quarantine + 4-gate anti-poisoning + append-only `decision_audit_log` SQLite triggers) |

---

## 2. Hexagonal Core & 3-Tier Multi-Language SPI

Engine boundary rules (`scripts/check-boundaries.sh`) enforce strict isolation: `internal/core/*` imports zero language frontends, and `internal/setup` imports zero `internal/{graph,vector,system}` internals.

- **Layer 0 — Build Scope (`internal/scope`)**: Language-native scope extraction (`go list`, `tsc`, `cargo`, `compile_commands.json`, Python, Java).
- **Tier A — Fast Structural Extraction (`internal/frontends/treesitter`)**: Tree-sitter CST extraction producing declarations, direct calls, imports, `file_blobs`, and 3-byte `file_trigrams` across Go, TypeScript, Python, Rust, C, C++, Java, Solidity, and Proto.
- **Tier B — Compiler/LSP/SCIP Semantic Enrichment**:
  - In-process Go compiler frontend (`internal/frontends/golang`: `go/packages`, `go/types`, SSA/VTA dynamic dispatch, concurrency facts).
  - External SCIP and LSP bridges (`internal/frontends/scipbridge`, `internal/frontends/lspbridge`) plus cross-language linkers (`internal/frontends/linkers`).
- **Incremental Orchestrator & Verifier (`internal/core/merge`, `internal/core/verify`)**: Computes reverse `file_deps` dirty closure, writes into a new `view_gen`, and guarantees `CompareCold` equivalence (`TotalDiff == 0`).

### Canonical `SymbolID` v2 Grammar

```ebnf
symbol_id    = lang ":" module_id ":" symbol_path [ "#" overload_sig ] [ "@" local_disamb ] ;
lang         = "go" | "py" | "ts" | "js" | "rs" | "c" | "cpp" | "java" | "sol" | "proto" ;
module_id    = import_or_crate_or_tu_path [ "@" ext_version ] ;
symbol_path  = container { "." member } ;
overload_sig = canonical_param_types ;
local_disamb = file_rel ":" decl_ordinal_or_rel_line ;
```

`symbols.sym_pk` stores a compact 64-bit surrogate integer key for fast joins, while `symbol_id` provides a globally stable key across snapshots, Git history, and `chunk_symbol_links`.

---

## 3. Unified SQLite v2.5 Schema (`internal/storage/sqlite/schema_v2.sql`)

| Table / Index | Purpose |
|---|---|
| `build_configs`, `view_generations` | Multi-config bitmasks and atomic `building -> active -> retired` snapshot publication |
| `file_blobs`, `file_deps`, `file_trigrams` | Zstd-framed source storage (1 row/file), line offset tables, dependency graph, and roaring-bitmap 3-byte trigram index |
| `symbols`, `edges`, `stmt_facts`, `unresolved_refs` | Declaration symbols with covering indexes, typed edges with provenance tiers, compact statement facts, and explicit unknown tracking |
| `reach_index`, `landmarks` | Precomputed depth-1..3 reverse reachability (sub-ms `code_impact`) and ALT shortest-path landmarks |
| `safety_findings` | Deterministic static CFG/concurrency/security/logic findings (`internal/analysis`) |
| `change_requests`, `change_request_parents`, `symbol_changes` | 3NF Git commit/PR history DAG with cross-batch parent continuity and anti-leakage `committed_at` cutoffs |
| `vector_chunks`, `vector_chunks_fts`, `chunk_symbol_links` | Bi-temporal (`valid_from`, `valid_until`, `superseded_by`, `recorded_at`, `drift_status`, `author_type`) hybrid chunks with both `vec_f32` and `vec_int8`+`vec_scale`, SQLite FTS5 lexical index, and N:M symbol links |
| `pending_decisions`, `decision_audit_log` | Quarantined decision staging and append-only audit log protected by `BEFORE UPDATE` / `BEFORE DELETE` SQLite `RAISE(ABORT)` triggers |

---

## 4. Hybrid Vector Bridge, INT8 Slab & Calibrated Fusion

Implemented in `internal/storage/vector` and `internal/retrieval`:

1. **Pure-Go 2-Stage Quantized KNN (`quantize.go`, `bridge.go`)**:
   - **Stage 1**: In-memory 8-way unrolled INT8 slab scan (`dims + 4` bytes/vector; e.g., `516 B/vec` at 512d — **7.94x** smaller than FP32-1024d and **19.84x** smaller than FP32-2560d) retrieves top-64 candidates.
   - **Stage 2**: Exact FP32 cosine rescore against SQLite `vec_f32` restores `Recall@10 = 1.0000` vs brute-force FP32.
2. **Multilingual Code+CJK Tokenization (`pkg/bm25`)**:
   - Splits `Latin <-> Hangul / Han / Kana` script transitions, strips Korean particles/endings deterministically, emits CJK bi-grams, and splits camelCase/snake_case code identifiers.
3. **Continuous Code-Switching Routing (`internal/retrieval/router`)**:
   - Computes ASCII code-identifier ratio dynamically so pure symbol/regex queries keep lexical/exact priority (`alpha = 0.85`) while CJK/natural-language rationale queries weight dense semantics appropriately (`0.22..0.85`), with explicit negation detection (`NegatedTerms`).
4. **Reference-Anchor Calibrated Fusion & Dual-Gate Abstention**:
   - Replaces brittle min-max normalization with absolute cosine and saturation-bounded BM25 calibration.
   - If neither dense cosine nor lexical coverage clears the abstention floor (and no exact symbol matches), returns `Abstained=true` (`Confidence="none"`) instead of hallucinating a false Top-1 hit.
5. **Pluggable Reranking (`reranker.go`)**:
   - Deterministic `CrossFeatureReranker` (incorporating `NegatedTerms` penalties, symbol anchor overlap, and provenance boosts) plus optional `HTTPReranker` (`POST /v1/rerank`).
6. **Embedding Defaults & Auto-Detection**:
   - **Default**: Ollama `qwen3-embedding:0.6b` (native `1024d`, 32K context, ~639 MB).
   - **Recommended high-precision**: Ollama `qwen3-embedding:4b` with Matryoshka `512d` (`--embed-dim 512`, ~2.5 GB).
   - **Offline deterministic wiring**: `hash` (`local-hash-<dim>`, default 256d; `mock` aliases `hash` in v2).
   - `cks reindex --v2` and `cks mcp --engine v2 --embedder auto` auto-detect `(embed_model, dims)` stored in `graph_v2.db`.

---

## 5. 3-Tier Approval-Gated Governance & Anti-Poisoning

Implemented in `internal/knowledge/governance.go`, `internal/mcp/facade/governance.go`, and `cmd/cks/knowledgecli`:

- **Tier 0 (Deterministic Facts)**: Code symbols, doc-comment constraints, ADRs, and Git history committed in protected branches (`author_type='deterministic'`).
- **Tier 1 (Quarantine Staging)**: Agent-proposed decisions via `code_record_decision` land exclusively in `pending_decisions` (`status='pending'`, `active_in_retrieval=false`) under single-transaction ACID protection (`writeMu` + SQLite tx) after passing 4 security gates:
  1. Valid `SymbolID` anchor check against active `view_gen`.
  2. Prompt-injection (EN/KO/JA/ZH) & secret scanner (AWS, OpenAI `sk-proj-`, GitHub `github_pat_`/`ghp_`, private keys); blocked payloads are redacted and logged to `decision_audit_log`.
  3. Intent-conflict check against existing `human_verified` constraints.
  4. Duplicate content hash & rate-limit guard.
- **Tier 2 (Human Approval & Audit)**: Only explicit human action (`cks knowledge approve` / `reject` / `revoke`) promotes a decision into active retrieval (`author_type='human_verified'`) or revokes it (restoring any superseded ADR atomically). `decision_audit_log` enforces append-only immutability at the SQLite trigger layer.

---

## 6. 7-Tool Compact Read-Only MCP Facade (`internal/mcp/facade`)

The default v2 MCP surface (`cks mcp --engine v2`) registers exactly **7 read-only tools** within a strict `<= 3,500 B` schema budget (measured `3,410 B`), returning lossless tabular **`CKX1`** by default (with `format="json"` opt-in):

| Tool | Purpose |
|---|---|
| `code_locate` | Exact symbol, trigram regex, FTS5, and semantic hybrid lookup |
| `code_context` | Single-turn token-budgeted anchored symbol bodies, callers/callees, safety alerts, and rationale |
| `code_flow` | Forward/backward/shortest-path execution and dispatch tracing |
| `code_impact` | Sub-ms D1/D2/D3 reverse blast-radius impact from `reach_index` |
| `code_verify_logic` | Safety, liveness, security, logic, and resource findings |
| `code_rationale` | Bi-temporal design constraints, ADRs, policies, and Git change history (`before_unix`) |
| `code_workspace` | Active `view_gen`, commit SHA, layer counts, and unresolved-ref summary |

Opt-in extensions keep the read-only default untouched: `--compat-v1-tools` adds legacy `cks.context.*` shims, and `--enable-governance-tools` opens `graph_v2.db` read-write and registers `code_record_decision`, `code_check_intent_conflict`, and `code_prepare_commit_rationale`.
