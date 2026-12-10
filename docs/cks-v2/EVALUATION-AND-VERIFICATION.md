# CKS v2 Evaluation & Verification Results

> Consolidated empirical verification ledger across the 50-case multilingual golden suite (`eval/golden`), the 60-case unbiased vector+system suite (`eval/ckvgolden` with sealed holdout), 3-model Ollama comparisons, lifecycle/anti-poisoning verification (S6), and 10K/50K INT8 slab scale tests (S7).

---

## 1. Release Quality, Boundary & Regression Gates

| Verification Gate | Command / Suite | Result | Measured Evidence |
|---|---|---|---|
| **Engine Boundaries** | `./scripts/check-boundaries.sh` | **PASS** | `engine boundaries: OK` (0 cross-engine violations, 0 pack-name leaks) |
| **Static Analysis & Format** | `make fmt-check`, `make vet`, `make golangci` | **PASS** | 0 `gofmt` drift, 0 `go vet` warnings, 0 `golangci-lint` issues |
| **Documentation Contract** | `make docs-check` | **PASS** | Contract tests + CLI `--help` walk across live documents clean |
| **Domain Artifacts Freshness** | `make check-domain-artifacts` | **PASS** | Committed policy/glossary renderings match domain entries |
| **Knowledge Manager Suites** | `make manager-test` | **PASS** | 10/10 suites including v2 `register`/`v2-sync`/`v2-status`/`doctor --connect` governance preservation |
| **Whole-Module Go Tests** | `make test` & `go test -race` | **PASS** | All Go packages pass with 0 data races |
| **7-Tool MCP Schema Budget** | `TestFacade_7ToolsSchemaSizeAndReadOnlyAnnotations` | **PASS** | `3,410 bytes` (`<= 3,500 B`), 7 read-only tools |
| **Holdout Integrity Seal** | `eval/ckvgolden` `VerifyHoldoutSeal` | **PASS** | Holdout SHA-256 `bff3517ef7c6a333c6dc46a0b46fe596bfaa0d35e206712e5f3c7410244caae9` verified |

---

## 2. 50-Case Multilingual Graph Golden Suite (`eval/golden`)

Measured via `TestFinal50Case4ArmReleaseEval` across 7 languages + cross-language linkers (`dev=11`, `tune=18`, sealed `holdout=21`):

| Metric | Gate Target | Baseline (v1) | CKS v2 (`arm3`) | Status |
|---|---:|---:|---:|:-:|
| **7-Language Verifier `CallRecall` / Misresolved** | `>= 0.99` / `0` | Go `1.000` / `0` | **7/7 `1.0000` / `0`** | **PASS** |
| **Incremental vs Cold `CompareCold` Diff** | `TotalDiff = 0` | Unsupported | **`0`** (across 4 mutation types) | **PASS** |
| **Single-File Incremental Build** | `<= 2,000 ms` | `40–60 s` (cold) | **`436–452 ms`** | **PASS** |
| **`code_impact` p95 Latency** | `< 2.0 ms` | `97.08 ms` | **`0.135 ms`** | **PASS** |
| **Go Stage-1 `SingleTurnCoreRecall` (15 cases)** | `>= 0.92` | `0.9000` | **`0.9333`** | **PASS** |
| **Go Stage-1 `AlertF1` / `ConstraintAdh` / `Halluc`** | `>= 0.85` / `>= 0.95` / `0` | `0.00` / `0.875` / `0` | **`0.875` / `1.000` / `0`** | **PASS** |
| **`all_50` / `holdout_21` Core Recall** | `>= 0.88` | — | **`0.927` / `0.904`** | **PASS** |
| **`all_50` / `holdout_21` Citation Hallucination** | `= 0` | `0` | **`0.000` / `0.000`** | **PASS** |
| **`all_50` / `holdout_21` Abstention** | `= 1.00` | — | **`1.000` / `1.000`** | **PASS** |
| **`all_50` / `holdout_21` Avg Tokens / Turn** | `<= 3,000` | `4,687.8` | **`1,273.7` / `1,127.0`** | **PASS** |

*Known limitation*: Non-Go Tier-A AST `RequiredEdgeRecall` (`0.652` all / `0.441` holdout) improves significantly when external SCIP/LSP indexers (`tsgo`, `pyright`, `rust-analyzer`, `clangd`, `jdtls`) are installed.

---

## 3. 60-Case Unbiased Vector+System Golden Suite (`eval/ckvgolden`)

Evaluated over 5 unbiased non-blockchain domains (45 artifacts, 60 queries: `dev 12 / tune 24 / holdout 24`) via `go test ./eval/ckvgolden/...`.

### 3.1 Stage Progression (`dev+tune` 36 cases)

| Stage / Configuration | R@5 | MRR@10 | nDCG@10 | SeedF1 | PackRec | RatCov | TempLeak | SupSupp | AbstRec | FalseAbst | HomCont | P50 (ms) | AvgTok |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Stage 0: `arm0_grep` | 0.648 | 0.626 | 0.498 | 0.000 | 0.000 | 0.729 | 1.000 | 0.667 | 0.000 | 0.000 | 0.409 | 2.33 | 996.0 |
| Stage 0: `arm3_baseline` (pre-upgrade) | 0.537 | 0.538 | 0.467 | 0.282 | 0.802 | 0.827 | 1.000 | 0.533 | 0.000 | 0.000 | 0.364 | 0.09 | 2704.9 |
| Wave V0 (`arm1_fts` CJK+Code BM25) | 0.740 | 0.707 | 0.590 | 0.417 | 0.828 | 0.770 | 1.000 | 0.667 | 0.000 | 0.000 | 0.364 | 0.02 | 1440.5 |
| Wave V1 (`arm5_cks_v2`, `bge-m3`) | 0.922 | 0.923 | 0.808 | 0.633 | 0.955 | 0.930 | 0.000 | 1.000 | 1.000 | 0.000 | 0.045 | 3.59 | 1533.0 |
| Wave V1 (`arm5_cks_v2`, `qwen3:4b@512`) | 0.944 | 0.909 | 0.847 | 0.684 | 0.961 | 0.931 | 0.000 | 1.000 | 1.000 | 0.000 | 0.000 | 3.78 | 1479.4 |
| Wave V2 (`arm5_cks_v2`, `qwen3:4b@2560`) | **0.960** | 0.914 | **0.856** | **0.721** | **0.976** | **0.933** | **0.000** | **1.000** | **1.000** | **0.000** | **0.000** | 4.63 | 1460.9 |

### 3.2 Final 3-Model Ollama Comparison (`all` 60 cases, `arm5_cks_v2`, Post-Hardening)

| Ollama Model | Size | Dim / Mode | Cold (ms) | Warm P50 (ms) | R@5 | MRR@10 | nDCG@10 | SeedF1 | PackRec | RatCov | TempLeak | SupSupp | AbstRec | FalseAbst | HomCont |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `bge-m3:latest` | 1.2 GB | 1024d | 66.4 | 4.07 | 0.863 | 0.876 | 0.782 | 0.601 | 0.890 | 0.878 | **0.000** | **1.000** | **1.000** | 0.036 | 0.061 |
| **`qwen3-embedding:0.6b`** *(default)* | **639 MB** | **1024d INT8** | **36.8** | 4.24 | **0.865** | 0.845 | 0.756 | **0.645** | **0.932** | **0.882** | **0.000** | **1.000** | **1.000** | 0.054 | 0.061 |
| `qwen3-embedding:0.6b` + `--rerank` | 639 MB | 1024d + rerank | **36.8** | 5.27 | 0.858 | 0.853 | 0.746 | **0.654** | **0.941** | 0.880 | **0.000** | **1.000** | **1.000** | 0.054 | 0.091 |
| `qwen3-embedding:4b` MRL 512d | 2.5 GB | 512d INT8 (20x) | 260.0 | **3.80** | **0.902** | 0.866 | **0.831** | 0.627 | 0.928 | **0.932** | **0.000** | **1.000** | **1.000** | **0.000** | 0.091 |
| **`qwen3-embedding:4b` MRL 512d + `--rerank`** *(high-precision)* | 2.5 GB | **512d INT8 + rerank** | 262.7 | 5.08 | **0.902** | **0.890** | 0.823 | **0.672** | **0.968** | **0.932** | **0.000** | **1.000** | **1.000** | **0.000** | **0.061** |

- **Sealed Holdout Generalization (`tune 24` vs `holdout 24`, `qwen3-embedding:4b@512 --rerank`)**: `PackRec` `0.964` vs `0.957` (gap `+0.007`), `RatCov` `0.933` vs `0.931` (gap `+0.002`), `nDCG@10` `0.830` vs `0.795` (gap `+0.035`), `TempLeak = 0.000`, `FalseAbst = 0.000`.

---

## 4. Scenario S6 (Lifecycle & Anti-Poisoning) and S7 (10K / 50K Scale)

### Scenario S6 — Governance, Drift, Zombie Purge & Anti-Poisoning (`TestScenarioS6_*`)
- **Drift Detection (`LC-01`)**: Mutating a linked symbol automatically flags linked rationale chunks `drift_status=suspect_drift` and emits a `CKX1` warning badge.
- **Zombie Cleanup (`LC-02`)**: Deleting a symbol removes dangling `chunk_symbol_links` and orphaned code chunks (`0` zombies).
- **Quarantine -> Approval -> Revocation (`LC-03`)**: Invalid `SymbolID` rejected (`ErrInvalidSymbolAnchor`); valid staged decision stays quarantined in `pending_decisions` (invisible to retrieval); `ApproveDecision` promotes to `human_verified`; `RevokeDecision` atomically removes active chunk, restores superseded ADR, and records append-only `decision_audit_log`.
- **Bi-Temporal Supersede (`LC-04`)**: Superseded ADRs are suppressed on current queries (`SupSupp = 1.000`) and cleanly restored under historical `before_unix` queries (`TempLeak = 0.000`).
- **Anti-Poisoning**: Indirect prompt injection (EN/KO/JA/ZH) and secret tokens (`AKIA...`, `sk-proj-...`, `github_pat_...`) are blocked (`ErrPoisoningDetected`), redacted, and logged with `0` retrieval leakage.

### Scenario S7 — 10K / 50K INT8 Slab Pareto & Cache (`eval/ckvgolden/scale_bench_test.go`)

| Corpus Scale (512d) | Filter Selectivity | Active Rows | p50 (ms) | p95 (ms) | Recall@10 vs FP32 | Errors |
|---|---|---:|---:|---:|---:|---:|
| **10,000 chunks** (47.0 MiB DB) | Unfiltered (100%) | 10,000 | **2.93–3.40** | 3.10–3.93 | **1.0000** | 0 |
| 10,000 chunks | Filter 50% / 5% / 0.5% | 5,000 / 500 / 50 | **1.95 / 0.68 / 0.57** | 2.36 / 0.74 / 1.75 | **1.0000** | 0 |
| **50,000 chunks** (234.3 MiB DB) | Unfiltered (100%) | 50,000 | **13.96** | **14.82** | **1.0000** | 0 |
| 50,000 chunks | Filter 50% / 5% / 0.5% | 25,000 / 2,500 / 250 | **7.83 / 1.64 / 1.23** | 8.42 / 1.79 / 1.52 | **1.0000** | 0 |

- **In-memory Vector Slab RAM (50K chunks)**: INT8 512d (+4B scale) = **24.60 MiB** vs FP32-1024d **195.31 MiB** (**7.94x**) and FP32-2560d **488.28 MiB** (**19.84x**).
- **Query Cache (`TestScaleCache_ZeroHTTPHits`)**: 50 repeated queries after initial miss trigger **0 `/api/embed` and 0 `/api/tags` HTTP calls**.
