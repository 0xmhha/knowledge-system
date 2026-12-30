# CKS v2 Documentation

This directory consolidates the core architecture, schema contracts, stage-by-stage verification results, and head-to-head performance benchmarks for the unified **CKS v2 (`graph_v2.db`)** hybrid graph + vector + history + governance engine.

## Index

| Document | Scope |
|---|---|
| [Architecture & Schema Contract](./ARCHITECTURE-AND-SCHEMA.md) | Unified SQLite v2.5 single-DB schema (`graph_v2.db`), Universal `SymbolID` v2 grammar, 3-Tier Language SPI, INT8/FP32 hybrid vector bridge, CJK/code tokenization, 3-tier approval-gated governance, and 7-tool compact `CKX1` MCP facade |
| [Evaluation & Verification Results](./EVALUATION-AND-VERIFICATION.md) | 50-case multilingual golden suite (`eval/golden`), 60-case unbiased vector+system suite (`eval/ckvgolden` with sealed holdout), 3-model Ollama comparison (`qwen3-embedding:0.6b`, `qwen3-embedding:4b` MRL 512d, `bge-m3`), lifecycle/anti-poisoning (S6), and 10K/50K INT8 slab Pareto benchmarks (S7) |
| [Performance Benchmark: CKS v2 vs `grep`](./BENCHMARK-VS-GREP.md) | Real-repository head-to-head latency, token footprint (`CKX1` vs `JSON` vs `git grep` vs `grep -rnI`), cold build vs incremental `cks reindex --v2`, and identified optimization targets |
| [Remaining P2 Decision Guide](./REMAINING-P2-DECISIONS.md) | Decision sheets, live `main@05715b58` metrics, option trade-offs, and acceptance criteria for the 8 remaining/deferred P2 items (`RR-C1`, `RR-C2`, `RR-C11`, `RR-C12`, `RR-D7`, `RR-E1`, `RR-E2`, `RR-E3`) |
| [Open Decisions](./OPEN-DECISIONS.md) | Four undecided follow-ups with options and a recommendation: viewer name and language, call extraction errors in the non-Go parsers, an automatic check of the Tier 1 script rules, and the adoption of `ruff` |

## Quick Command Reference

- **Default Ollama embedding**: `qwen3-embedding:0.6b` (native `1024d`, ~639 MB)
- **Recommended high-precision embedding**: `qwen3-embedding:4b` with Matryoshka `512d` (`--embed-dim 512`, ~2.5 GB, ~20x INT8 memory reduction vs FP32 2560d)

```sh
# 1. Direct CLI blue-green v2 build (high-precision 4b MRL 512d example)
bin/cks init --engine v2 --src /abs/source --dataset /abs/dataset-v2 \
    --config-out /abs/setup-v2.yaml --embedder ollama \
    --model-name qwen3-embedding:4b --embed-dim 512
bin/cks setup --config /abs/setup-v2.yaml --version auto

# 2. In-place incremental refresh (auto-detects stored model & dim; preserves pending/approved decisions)
bin/cks reindex --v2 --src /abs/source --db /abs/dataset-v2/graph_v2.db

# 3. Serve 7-tool compact v2 MCP facade over stdio
bin/cks mcp --engine v2 --dataset /abs/dataset-v2 --embedder auto
```

## Migrating from Legacy v1 Datasets

Legacy v1 datasets (separate `graph` and `vector` directories without `graph_v2.db` and `v2-manifest.json`) and v1 dataset digests are retired. `cks setup` refuses `--engine v1` and refuses building in place into a legacy v1 `--out` directory; rebuild into a fresh v2 `--out` directory instead:

```sh
bin/cks setup --src /abs/source --out /abs/dataset-v2 \
    --embedder ollama --model-name qwen3-embedding:0.6b
```

Note that `--graph-bin` is retained only so v2 builds hash `ckg` under the `engine-ckg` input digest role for backward-compatible dataset IDs; v2 builds execute only `cks`.

See also the [root quick start](../../README.md), [installation guide](../INSTALLATION.md), and [knowledge-manager v2 lifecycle](../../plugins/knowledge-manager/README.md).
