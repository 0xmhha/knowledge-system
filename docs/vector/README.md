# Vector documentation

| Need | Current reference |
|---|---|
| Engine use | [INSTALLATION.md](../INSTALLATION.md) (`ckv`, `cks build --mode=ckv`) |
| Packages and pipelines | [ARCHITECTURE.md](./ARCHITECTURE.md) |
| Chunk/citation/manifest/storage contracts | [SCHEMA.md](./SCHEMA.md) |
| MCP tools | [mcp-tools.md](./mcp-tools.md) |
| Models and consumer integration | [embedder-integration.md](./embedder-integration.md) |
| Optional in-process ONNX runtime | [d1-installation-guide.md](./d1-installation-guide.md) |
| Measurement definitions | [eval-metrics.md](./eval-metrics.md) |
| Unfinished and deferred scope | [remaining work](../REMAINING-WORK.md) |

The CLI default is Ollama `qwen3-embedding:0.6b` (native 1024d; recommended high-precision tier: `qwen3-embedding:4b` with `--embed-dim 512`). Mock checks wiring and contributes no semantic-quality evidence. Alternative model bytes, dimensions and prefix policy must match the index; model recommendations from old experiments do not change the current default. Source fixtures and frozen results retain their original revision.
