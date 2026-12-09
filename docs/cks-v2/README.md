# CKS v2 Documentation

This directory consolidates the core architecture, schema contracts, stage-by-stage verification results, and head-to-head performance benchmarks for the unified **CKS v2 (`graph_v2.db`)** hybrid graph + vector + history + governance engine.

## Index

| Document | Scope |
|---|---|
| [Architecture & Schema Contract](./ARCHITECTURE-AND-SCHEMA.md) | Unified SQLite v2.5 single-DB schema (`graph_v2.db`), Universal `SymbolID` v2 grammar, 3-Tier Language SPI, INT8/FP32 hybrid vector bridge, CJK/code tokenization, 3-tier approval-gated governance, and 7-tool compact `CKX1` MCP facade |
| [Evaluation & Verification Results](./EVALUATION-AND-VERIFICATION.md) | 50-case multilingual golden suite (`eval/golden`), 60-case unbiased vector+system suite (`eval/ckvgolden` with sealed holdout), 3-model Ollama comparison (`qwen3-embedding:0.6b`, `qwen3-embedding:4b` MRL 512d, `bge-m3`), lifecycle/anti-poisoning (S6), and 10K/50K INT8 slab Pareto benchmarks (S7) |
| [Performance Benchmark: CKS v2 vs `grep`](./BENCHMARK-VS-GREP.md) | Real-repository head-to-head latency, token footprint (`CKX1` vs `JSON` vs `git grep` vs `grep -rnI`), cold build vs incremental `cks reindex --v2`, and identified optimization targets |

## Quick Command Reference

- **Default Ollama embedding**: `qwen3-embedding:0.6b` (native `1024d`, ~639 MB)
- **Recommended high-precision embedding**: `qwen3-embedding:4b` with Matryoshka `512d` (`--embed-dim 512`, ~2.5 GB, ~20x INT8 memory reduction vs FP32 2560d)

```sh
# 1. Guided blue-green v2 build + stdio verification
tools/setup/ks-setup --engine v2 --src /abs/source --out /abs/dataset-v2 --yes

# 2. Direct CLI blue-green v2 build (high-precision 4b MRL 512d example)
bin/cks init --engine v2 --src /abs/source --dataset /abs/dataset-v2 \
    --config-out /abs/setup-v2.yaml --embedder ollama \
    --model-name qwen3-embedding:4b --embed-dim 512
bin/cks setup --config /abs/setup-v2.yaml --version auto

# 3. In-place incremental refresh (auto-detects stored model & dim; preserves pending/approved decisions)
bin/cks reindex --v2 --src /abs/source --db /abs/dataset-v2/graph_v2.db

# 4. Serve 7-tool compact v2 MCP facade over stdio
bin/cks mcp --engine v2 --dataset /abs/dataset-v2 --embedder auto
```

See also the [root quick start](../../README.md), [guided setup guide](../../tools/setup/README.md), [coordinated setup reference](../../system/docs/SETUP.md), and [knowledge-manager v2 lifecycle](../../plugins/knowledge-manager/README.md).
