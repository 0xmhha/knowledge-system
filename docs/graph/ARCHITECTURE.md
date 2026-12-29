# Graph architecture

CKG is the graph engine mode in the consolidated knowledge-system module. `cmd/ckg` and `cmd/cks/buildcli` own the CLI, `internal/v2build` / `internal/core` / `pkg/frontend` / `pkg/store/sqlite` implement parsing/build/storage, and `pkg/graph` (along with `pkg/spi`) exposes the contracts consumed by the other layers. Shared lexical ranking is in `pkg/bm25`.

## Source to graph

The build pipeline detects source files, parses Go/TypeScript/Solidity/Proto, resolves and links references, composes graph relationships, clusters and scores, then persists the result. Incremental routing and input-sensitive cache keys are described in [INCREMENTAL.md](./INCREMENTAL.md). Policy/security overlays and cross-function lock propagation are explicit build options; they are not independent policy verification or a general dataflow/taint engine.

Structural, semantic, execution, concurrency, distributed and temporal relations use the types in [SCHEMA.md](./SCHEMA.md). Schema/version/type counts belong there rather than being repeated in each guide. Canonical identity joins graph symbols to vector chunks; internal node IDs are not the cross-engine join contract.

SQLite is the default store. The PostgreSQL integration is opt-in; supported selection and connection arguments come from `ckg build --help`. Graph builds are deterministic and do not call an LLM. Optional native/parser coverage and unresolved dynamic calls must not be interpreted as complete whole-program semantics.

### Language-server enrichment (`--lsp`)

`cks build` and `cks reindex` (and the `ckg`/`ckv` wrappers of both) start no language server by default (`--lsp=off`). Python, Rust, Java, C/C++ and TypeScript/JavaScript then keep their tree-sitter and scope results, and edges carry the provenance tier those produced. The SDK (`pkg/cks`) uses the same default.

`--lsp=on` starts the installed servers (`rust-analyzer`, `jdtls`, `clangd`, `tsgo` or `typescript-language-server`, `pyright-langserver` or `basedpyright-langserver`) to raise edge precision. A language server can run code from the repository it opens, so the opt-in path launches each server this way:

- The binary must resolve outside the repository; empty, relative and in-repository `PATH` entries are dropped.
- The environment is rebuilt from an allowlist, so tokens and cloud credentials in the caller's environment are not passed on. `HOME`, the XDG directories and `TMPDIR` point to a private per-session directory, and the working directory is that directory, not the repository. The directory and the server's process group are removed when the session closes.
- `rust-analyzer` gets `cargo.buildScripts.enable=false`, `procMacro.enable=false` and `checkOnSave=false`, with `RUSTC_WRAPPER`/`RUSTC_WORKSPACE_WRAPPER` cleared, `RUSTC` set to `rustc` so a `build.rustc` in the repository's `.cargo/config.toml` is ignored, and Cargo offline.
- `jdtls` gets Gradle and Maven import, the Gradle wrapper, annotation processing and autobuild turned off, and a `-data` workspace in the session directory.
- `clangd` runs with `--enable-config=false`, `--clang-tidy=false` and `--background-index=false`; any `--query-driver` is removed.
- `typescript-language-server` is pointed at the TypeScript installed next to it (never the repository's `node_modules`), with typings acquisition off and no plugins. `tsgo` gets automatic type acquisition turned off.
- `pyright` has no setting that stops it from running the interpreter it finds, so the environment sets `PYTHONSAFEPATH=1` and `PYTHONNOUSERSITE=1`. `pylsp` is not launched because it loads third-party plugins.

Turn it on only for repositories you trust: the settings above narrow what a server runs, but a server is still a large program reading untrusted input.

#### Verified real-server hardening matrix (`RR-D7`)

Positive/negative live control tests live in `pkg/frontend/lspbridge/hardened_live_test.go` and can be executed across all four language servers via the opt-in `.github/workflows/lsp-security-matrix.yml` (`workflow_dispatch`, `CKS_LIVE_LSP_MATRIX=1`):

| Server | Verified Controls | Tested Version / Runner |
|---|---|---|
| `clangd` | Positive control loads repo `.clangd` and runs `--query-driver` fake compiler; hardened launch (`--enable-config=false`, stripped `--query-driver`) blocks both | Apple `clangd 21.0.0` (macOS arm64, runs automatically when `clangd` is on `PATH`) + Ubuntu `clangd` via `lsp-security-matrix` |
| `rust-analyzer` | Blocks `build.rs` execution even when repository ships `rust-analyzer.toml` attempting to re-enable `cargo.buildScripts`/`procMacro` | Opt-in `lsp-security-matrix` (`rustup` `rust-analyzer`) |
| `typescript-language-server` | Pins bundled `tsserver.js` outside repository; blocks execution of malicious `<repo>/node_modules/typescript/lib/tsserver.js` | Opt-in `lsp-security-matrix` (`typescript-language-server 4.3.3` + `typescript 5.8.3`) |
| `jdtls` | Disables Gradle/Maven import, wrapper, and annotation processing against repo `build.gradle`, `.project`, `.factorypath` | Opt-in `lsp-security-matrix` (Eclipse JDTLS `1.44.0`, OpenJDK 21) |

The toolchain probes that run on every build, with or without `--lsp` (`go`, `cargo` and `rustc`, `tsc`, `javac`, `python3`, `clangd`/`clang`/`gcc`), and `cks filelist` resolve their tools the same way: only absolute `PATH` entries outside the repository are searched, a binary inside it is never run, and the child gets that reduced `PATH`. Cargo and rustc also run with `RUSTC=rustc`, empty rustc wrappers, `RUSTUP_AUTO_INSTALL=0` and `RUSTUP_TOOLCHAIN` set to the operator's toolchain (the caller's `RUSTUP_TOOLCHAIN`, else rustup's `default_toolchain`), so `.cargo/config.toml` cannot name a program, and `rust-toolchain.toml` cannot either while one of those is set. When neither `RUSTUP_TOOLCHAIN` nor rustup's `default_toolchain` is set and the repository contains a `rust-toolchain.toml`/`rust-toolchain` override file or the resolved tool is a rustup proxy, `cargo`/`rustc` probes and `rust-analyzer` fail closed (`execguard.ErrRustToolchainNotPinned`) instead of letting `rust-toolchain.toml` select a toolchain (scope extraction falls back to static `Cargo.toml`/filesystem discovery without running `cargo`). `cks filelist` runs `go list` with `-buildvcs=false`, git overrides and a private `HOME`, so go never runs git in the repository, where its fsmonitor or filter commands would run.

## Public surfaces

- `ckg build`: build or update a deterministic Graph-DB (`cks build --mode=ckg`).
- `cks viewer` / `cks-viewer`: serve the unified Pure-Go dashboard (`pkg/viewerapi`). With `--auth-token-file`, a browser logs in with the token as the password and other clients send it as a bearer token; the token is not forwarded to an `--api-url` backend. Browsers attach this login to requests on their own, so review it before adding a viewer API that changes state.
- `ckg mcp`: stdio graph tools, registered in [internal/mcp/facade](../../internal/mcp/facade).
- `cks doctor`: project/dataset parity and health inspection.
- `go test ./eval/golden` and `go test ./internal/core/verify/...`: compiler ground-truth verification and 8-language linker-level golden gates; [evaluation](./EVAL.md) records their limits.

The twelve graph MCP registrations include symbol/callers/callees/subgraph/text/context/impact/concurrency/history/evidence queries and the bounded retained Go [value/control dependence query](./VALUE-DEPENDENCIES.md), plus opt-in [Go rule candidates](./GO-RULE-CANDIDATES.md). Storage-reader validation is shared by registration; a custom integration must preserve the retrieval boundary.

## Developer boundaries

Consumer engines use `pkg/graph` rather than importing graph implementation internals. New fields must round-trip through readers/writers and supported old stores. A cache schema change and a public manifest compatibility change are distinct decisions. [Verification checklist](./VERIFICATION-CHECKLIST.md) covers surface and negative-path testing; [purpose](./VISION.md) defines the responsibility boundary.

Current graph support does not establish independent coding-agent answer quality, external benchmark completion, or whole-program CFG/PDG precision. The on-demand Go layer has explicit scalar/normal-exit, type/import, alias/effect and cost boundaries; follow-ups remain in [remaining work](../REMAINING-WORK.md).

CKS exposes33 tools, including the read-only [policy/security annotation query](./POLICY-SECURITY.md). CKG remains12 tools; this query reuses the retained graph through CKS.
