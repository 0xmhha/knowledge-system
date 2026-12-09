# Performance Benchmark: CKS v2 (`graph_v2.db`) vs `git grep` & `grep -rnI`

> Real-world head-to-head latency and LLM token benchmark comparing freshly built `bin/cks mcp --engine v2` (default lossless `CKX1` wire format and `JSON`) against `git grep -n` and POSIX `grep -rnI` on the full `knowledge-system` monorepo.

---

## 1. Test Environment & Dataset Scale

- **Repository revision**: `feat/cks-v2-option-c` (`0514d997`) — **34,621 tracked files** (`1,977` Go files plus Python, TypeScript, Solidity, Markdown, and retained evaluation fixtures).
- **Unified v2 DB (`graph_v2.db`, `702.27 MiB`)** built with live local Ollama **`qwen3-embedding:0.6b` (`1024d`)**:
  - `file_blobs`: `3,311` (`2,005` production + `1,306` test)
  - `symbols`: `42,016` (`30,895` production + `9,539` test + `1,582` outside)
  - `edges`: `267,785` | `stmt_facts`: `321,271` | `file_trigrams`: `136,374` | `reach_entries`: `30,895`
  - `vector_chunks`: `40,437` (`39,388` code + `518` constraint + `380` doc + `200` commit)
  - `chunk_symbol_links`: `372,824` | `change_requests`: `200` (`32,216` symbol changes) | `safety_findings`: `870`
- **Build & Incremental Reindex Timings**:
  - Cold graph parse + score + persist (`3,311` files): **`18.69 s`** (`extract_fast` `1.37 s`, `enrich_semantic` `9.15 s`, `cross_lang_link` `1.69 s`, `assemble_score` `0.75 s`, `persist` `3.31 s`, `rebuild_indexes` `2.41 s`).
  - Cold full knowledge + live Ollama embedding (`40,486` chunks, including archived evaluation snapshots): `3,427.5 s` (`57m 07s`).
  - Warm no-op incremental `cks reindex --v2`: graph `scope_diff` across `3,311` files = **`550 ms`** (`Route: "clean"`, `0` code files re-parsed); total run `63.89 s` (**53.6x faster** than cold build; auto-detected `ollama` / `qwen3-embedding:0.6b` / `1024d`).
- **MCP Server Overhead**: Persistent stdio startup + `initialize` = **`1,675 ms`** (once per session); first cold `code_locate(exact)` = **`0.499 ms`**.
- **Methodology**: 12 realistic coding-agent tasks across 5 categories; 7 timed warm iterations per task for CKS v2 (`CKX1` and `JSON`) and `git grep -n`, 1 timed scan for POSIX `grep -rnI` (excluding `.git`, `node_modules`, `vendor`, `bin`). Tokens reported as `ceil(chars / 4)` (subword token ratios closely track the same savings; raw machine-readable baseline saved in [benchmark-vs-grep-baseline.json](./benchmark-vs-grep-baseline.json)).

---

## 2. Headline Summary (All 12 Tasks)

| Metric | **CKS v2 (`CKX1`)** | CKS v2 (`JSON`) | `git grep -n` | `grep -rnI` | `git grep` + File Read |
|---|---:|---:|---:|---:|---:|
| **Median p50 Latency** | **148.6 ms** | 143.2 ms | 739.5 ms | 5,398.9 ms | 739.5 ms+ |
| **Speedup (CKS v2 vs Baseline)** | **1.0x** | 1.0x | **4.98x faster** | **36.34x faster** | **~5.0x faster** |
| **Total Tokens (all 12 tasks)** | **7,832** | 65,050 | 230,973 | 231,651 | 233,973 |
| **Token Reduction (CKS v2 vs Baseline)** | — | **-87.96%** | **-96.61% (29.5x)** | **-96.62% (29.6x)** | **-96.65% (29.9x)** |
| **Total Tokens Excl. Outlier `A3` (11 tasks)** | **7,763** | 64,140 | 44,901 (**-82.71%**) | 45,211 (**-82.83%**) | 47,901 (**-83.79%**) |

---

## 3. Category Breakdown

| Category | Tasks | CKS (`CKX1`) p50 | `git grep` p50 | `grep -rnI` p50 | Speedup (`git` / `grep`) | CKS (`CKX1`) Tok | `git grep` Tok | `git grep+Read` Tok | Token Delta vs `git grep` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **A. Exact Symbol Locate** (`code_locate exact`) | 3 | **0.071 ms** | 688.9 ms | 5,412.8 ms | **9,703x / 76,236x** | **164** | 188,587 | 188,587 | **-99.91%** |
| **B. Regex / Trigram Search** (`code_locate regex`) | 2 | **119.3 ms** | 1,687.8 ms | 5,670.8 ms | **14.2x / 47.5x** | 1,208 | 1,134 | 1,134 | +6.53% |
| **C. Full Symbol Context** (`code_context`) | 3 | **230.2 ms** | 716.6 ms | 5,263.4 ms | **3.1x / 22.9x** | **2,890** | 15,023 | 16,313 | **-80.76%** (-82.28% vs +Read) |
| **D. Impact & Call Flow** (`code_impact` / `code_flow`) | 2 | **116.3 ms** | 775.6 ms | 5,261.9 ms | **6.7x / 45.2x** | **2,372** | 20,710 | 21,613 | **-88.55%** (-89.03% vs +Read) |
| **E. Natural-Language Semantic** (live `qwen3:0.6b`) | 2 | **528.9 ms** | 4,402.0 ms | 15,194.1 ms | **8.3x / 28.7x** | **1,198** | 5,519 | 6,326 | **-78.29%** (-81.06% vs +Read) |

---

## 4. Per-Task Measurements (Baseline)

| Task ID | Tool / Mode | CKS (`CKX1`) p50 | `git grep` p50 | `grep -rnI` p50 | CKS (`CKX1`) Tok | CKS (`JSON`) Tok | `git grep` Tok (lines) | `git grep+Read` Tok |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| `A1_locate_exact_verify_v2` | `code_locate(exact)` | **0.055 ms** | 966.2 ms | 7,410.7 ms | **46** | 525 | 203 (8) | 203 |
| `A2_locate_exact_search_hybrid` | `code_locate(exact)` | **0.071 ms** | 686.8 ms | 5,412.8 ms | **49** | 548 | 2,312 (78) | 2,312 |
| `A3_locate_exact_promote` | `code_locate(exact)` | **0.111 ms** | 688.9 ms | 5,011.9 ms | **69** | 910 | 186,072 (785) | 186,072 |
| `B1_regex_wal_checkpoint` | `code_locate(regex)` | **84.741 ms** | 2,674.8 ms | 5,987.9 ms | **866** | 4,692 | 910 (21) | 910 |
| `B2_regex_pending_decisions` | `code_locate(regex)` | **153.898 ms** | 700.8 ms | 5,353.8 ms | 342 | 2,708 | **224** (7) | 224 |
| `C1_context_verify_v2` | `code_context(exact)` | **341.863 ms** | 716.6 ms | 4,832.6 ms | 938 | 7,235 | 203 (8) | 649 |
| `C2_context_open_readonly` | `code_context(exact)` | **230.202 ms** | 757.4 ms | 5,263.4 ms | **950** | 5,904 | 13,194 (301) | 13,644 |
| `C3_context_build_incremental` | `code_context(exact)` | **143.220 ms** | 696.9 ms | 5,385.1 ms | **1,002** | 7,357 | 1,626 (59) | 2,020 |
| `D1_impact_publish_viewgen` | `code_impact(d=2)` | **0.188 ms** | 721.6 ms | 5,502.7 ms | **811** | 5,090 | 1,682 (61) | 2,151 |
| `D2_flow_build_plan` | `code_flow(d=2)` | **232.504 ms** | 829.7 ms | 5,021.1 ms | **1,561** | 19,452 | 19,028 (160) | 19,462 |
| `E1_nl_drift_quarantine` | `code_locate(auto)` | **308.705 ms** | 3,652.6 ms | 12,240.6 ms | **201** | 2,992 | 3,048 (102) | 3,508 |
| `E2_nl_int8_slab_rescore` | `code_context(nl)` | **749.068 ms** | 5,151.4 ms | 18,147.5 ms | **997** | 7,637 | 2,471 (100) | 2,818 |

---

## 5. Honest Tradeoffs & Optimization Targets Identified

1. **Small-Match Regex Token Overhead (`B1` / `B2`)**:
   - While `code_locate(kind="regex")` is **14.2x faster** than `git grep -E` and **47.5x faster** than `grep -rnEI`, when `include_body=false` it still renders full enclosing symbol card sections (`CKX1 section=core`) instead of ultra-compact line-anchored matches, causing `B2` (7 hits) to use `342` tokens vs `git grep`'s `224` tokens.
   - **Follow-up Target #1**: Emit ultra-compact line-anchored match rows in `code_locate(kind="regex")` when `include_body=false`, cutting regex token overhead below `git grep` even on small hit sets.
2. **Clean Incremental `cks reindex --v2` Markdown Re-Embed Churn**:
   - On an unchanged working tree, graph `scope_diff` completes in **`550 ms`**, yet `IncrementalSyncRepo` reported `DocChunksUpdated=12, DocChunksDeleted=9`, triggering redundant Ollama calls and extending total incremental time to `63.9 s`.
   - **Follow-up Target #2**: Stabilize Markdown chunk ID / content-hash reconciliation in incremental knowledge sync so an unchanged repo reports `DocChunksUpdated=0, DocChunksDeleted=0` with `0` Ollama calls and completes in `< 2 s`.
3. **Cold Vector Embedding Scope on Fixture-Heavy Monorepos**:
   - Cold graph indexing of `3,311` files took only `18.69 s`, whereas embedding all `40,486` chunks (including archived `system/eval` snapshots and non-callable symbols) took `56m 48s` on local Ollama. Excluding archived fixtures or scoping build roots cuts cold embedding time proportionally.

---

## 6. Post-Optimization Verification (`perf/cks-v2-regex-and-doc-sync`)

Follow-up Targets #1 and #2 above were implemented and re-measured with the identical 12-task benchmark harness and live local Ollama (`qwen3-embedding:0.6b`, `1024d`):

1. **Ultra-Compact Regex Locate (`CKX1 @hits`)**: Added a lossless `@hits` (`file,line,qname,match`) compact section for `code_locate(kind="regex", include_body=false)`, removing duplicated `--- BODY` blocks while preserving multiple matched lines per symbol (`include_body=true` and `json` outputs remain unchanged).
2. **Zero-Churn Clean Incremental `cks reindex --v2` + Fast Markdown Linking**: Separated markdown vs code-comment fingerprints (`language = 'markdown'`) to eliminate spurious `decision`/`invariant` re-embeddings and false code-comment `adr`/`policy` deletions; queried `vector_chunks` per `source_kind` via `idx_vc_active_kind` (`1,431 ms -> 134 ms`); replaced $O(|D| \times |S| \times |T|)$ Markdown symbol matching with an exact $O(|D| \times |T|)$ single-pass tokenizer + dual rarest-anchor index (`40K symbols x 200 docs` in `~7 ms`); and deferred full symbol loading on clean no-op runs.

### Before vs After: Clean No-Op Incremental `cks reindex --v2`

| Metric | Before (`0514d997`) | After (`perf/cks-v2-regex-and-doc-sync`) | Delta |
|---|---:|---:|---:|
| **Total Clean Reindex Time** | `63.89 s` | **`8.24 s`** (run 1: `8.40 s`, run 2: `8.24 s`) | **-87.11% (7.76x faster)** |
| `scope_diff` (`Route: "clean"`) | `550 ms` | **`530 ms`** | -3.6% |
| `DocChunksUpdated` | `12` | **`0`** | **-100%** |
| `DocChunksUnchanged` | `368` | **`384 / 384`** | **100% cache hit** |
| `DocChunksDeleted` | `9` (false code-comment drops) | **`0`** | **0 false deletions** |
| `LinksWritten` | `8,871` | **`0`** | **-100%** |
| Ollama `/api/embed` Calls | `12` chunks | **`0`** | **-100%** |

### Before vs After: Category B (`code_locate regex`) & 12-Task Overall

| Scope / Task | Metric | Before (`0514d997`) | After | Before -> After | vs `git grep` (After) |
|---|---|---:|---:|---:|---:|
| `B1_regex_wal_checkpoint` | CKS (`CKX1`) Tokens | `866` | **`450`** | **-48.04%** | **-53.32%** (`450` vs `964`) |
| `B1_regex_wal_checkpoint` | CKS (`CKX1`) p50 | `84.741 ms` | **`82.311 ms`** | -2.87% | **30.04x faster** |
| `B2_regex_pending_decisions` | CKS (`CKX1`) Tokens | `342` | **`241`** | **-29.53%** | **-4.37%** (`241` vs `252`) |
| `B2_regex_pending_decisions` | CKS (`CKX1`) p50 | `153.898 ms` | **`139.564 ms`** | -9.31% | **4.80x faster** |
| **Category B Total** | CKS (`CKX1`) Tokens | `1,208` (`+6.53%` vs `git grep`) | **`691`** | **-42.80%** | **-43.17%** (`691` vs `1,216`; `-39.07%` vs old `1,134`) |
| **Category B Total** | CKS (`CKX1`) Median p50 | `119.320 ms` | **`110.938 ms`** | -7.02% | **14.16x** (`git`) / **47.70x** (`grep`) |
| **All 12 Tasks Total** | CKS (`CKX1`) Tokens | `7,832` (`-96.61%`) | **`7,416`** | **-5.31%** | **-96.81% (31.3x)** (`-96.85%` vs `+Read`) |
| **Excl. Outlier `A3` (11 Tasks)** | CKS (`CKX1`) Tokens | `7,763` (`-82.71%`) | **`7,347`** | **-5.36%** | **-84.11%** (`7,347` vs `46,239`) |
| **All 12 Tasks Median p50** | Latency | `148.559 ms` | **`139.781 ms`** | **-5.91%** | **4.88x** (`git`) / **38.80x** (`grep`) |
| **Categories Winning Both Speed & Tokens** | Count | `4 / 5` | **`5 / 5`** | **Full sweep** | All 5 categories faster + fewer tokens |
