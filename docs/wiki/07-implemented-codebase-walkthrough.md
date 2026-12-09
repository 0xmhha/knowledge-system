# 07. CKS v2 구현 코드베이스 워크스루 & 실측 벤치마크 가이드

> **대상 브랜치**: `feat/cks-v2-option-c` · **연계 위키**: [00 인덱스](./00-index.md) · [01 선행 산출물](./01-prior-deliverables-guide.md) · [02 저장소](./02-storage-and-sqlite-v2.md) · [03 검색/랭킹](./03-graph-ranking-and-retrieval.md) · [04 컴파일러 SPI](./04-compiler-spi-and-multilang.md) · [05 Safety/UX](./05-safety-liveness-antislop-and-llm-ux.md) · [06 평가](./06-golden-dataset-and-evaluation.md)

앞선 `01`~`06` 문서가 **"왜 이런 아키텍처와 알고리즘을 설계했는가?"** 를 다뤘다면, 이 문서는 그 설계가 **`feat/cks-v2-option-c` 브랜치의 실제 Go 코드와 SQLite v2 스키마로 어떻게 구현되었는지** 를 한 줄씩 따라가는 **실전 코드 지도**입니다.

---

## 1. 구현 아키텍처 지도 (Package-by-Package Code Map)

### 1.1 직관적 계층 구조: "코어는 언어를 모른다"

거대한 코드 분석기에서 가장 흔한 실패 원인은 **의존성 엉킴**입니다. 그래프 저장·점수 계산·검색 엔진이 `go/packages` 나 `clangd` 를 직접 `import` 하기 시작하면, 새 언어를 하나 추가할 때마다 핵심 엔진 전체를 고쳐야 합니다.

CKS v2(Option C)는 이를 막기 위해 **Hexagonal Architecture (포트와 어댑터)** 를 채택했습니다.
- **중앙 코어(`internal/core/*`)**: 오직 언어 중립 계약([model.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/model/model.go)), 심볼 ID 문법([identity.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/identity/identity.go)), 추상 SPI 인터페이스([frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/spi/frontend.go))만 알고 있습니다.
- **외부 플러그인(`internal/scope/*`, `internal/frontends/*`)**: 코어가 정의한 `ScopeExtractor`, `LanguageFrontend`, `LanguageVerifier`, `CrossLangLinker` 인터페이스를 구현해 `spi.Registry` 에 자신을 등록합니다.
- **기계적 경계 감시**: [TestCoreHasZeroFrontendImports](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/verify/verify_test.go#L225-L289) 테스트가 `go list -json ./internal/core/...` 로 직·간접 역참조 **0건**을 CI 수준에서 강제합니다.

```mermaid
flowchart TB
  CLI_CKS["cmd/cks (evalcli/golden.go)"] --> EVAL["eval/golden (50건 4-Arm 하네스)"]
  CLI_CKG["cmd/graph/mcp.go (--facade-v2)"] --> FACADE["internal/mcp/facade (7-Tool Compact MCP)"]
  FACADE --> COMP["internal/retrieval/composer (6-Stage Pipeline)"]
  FACADE --> WIRE["internal/mcp/wire (CKX1 포맷)"]

  COMP --> ROUTER["internal/retrieval/router (QueryKind + Alpha)"]
  COMP --> TRIG["internal/retrieval/trigram (3-Byte Pre-Filter)"]
  COMP --> ELIDE["internal/frontends/treesitter (AST Elider + Pool)"]
  COMP --> VEC["internal/storage/vector (KNN + N:M Bridge + Continuous-alpha)"]
  COMP --> SCORE["internal/core/score (HITS, PPR, ReachIndex, ALT A*)"]
  COMP --> SQL["internal/storage/sqlite (SQLite v2 18 Tables)"]

  EVAL --> MERGE["internal/core/merge (Orchestrator: BuildCold / BuildIncremental)"]
  EVAL --> VERIFY["internal/core/verify (VerifyGeneration / CompareCold)"]

  MERGE --> SPI["internal/core/spi (Hexagonal SPI + Registry)"]
  MERGE --> SCORE
  MERGE --> SQL
  MERGE --> TRIG

  SPI --> MODEL["internal/core/model + identity (SymbolID v2 / SymPKForGen)"]
  SCOPE["internal/scope/* (golang, typescript, python, rust, java, cc)"] -.->|"implements ScopeExtractor"| SPI
  FE["internal/frontends/* (7 Languages + 3 Linkers)"] -.->|"implements Frontend / Verifier / Linker"| SPI
  FE --> CFG["internal/analysis/cfg + rules (CFG / Reaching-Defs / 11 Rules)"]
  FE --> BRIDGE["internal/frontends/scipbridge + lspbridge"]
```

### 1.2 Wave 0~4 전체 패키지-파일 매핑 표

| 계층 | 패키지 | 핵심 파일 | 구현 역할 및 주요 심볼 |
|---|---|---|---|
| **Core 계약** | `internal/core/model` | [model.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/model/model.go) | `ProvenanceTier` (`1..5`), `Layer` (`production`/`test`/`generated`/`outside`), `EdgeKindID` (`1..54`), `Symbol`, `Edge`, `StmtFact`, `ReachEntry`, `SafetyFinding` |
| **Core 식별자** | `internal/core/identity` | [identity.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/identity/identity.go) | Canonical SymbolID v2 (`Format`, `Parse`, `SimpleName`), 결정론적 63비트 대리키 `SymPK`, 세대 격리 키 `SymPKForGen` |
| **Core SPI** | `internal/core/spi` | [frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/spi/frontend.go) | `ScopeExtractor`, `LanguageFrontend` (`ExtractFast`/`EnrichSemantic`/`Dependencies`), `OnDemandAnalyzer`, `LanguageVerifier`, `CrossLangLinker`, `Registry` |
| **Core 그래프/점수** | `internal/core/score` | [score.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/score/score.go), [hits_ppr.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/score/hits_ppr.go), [reach.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/score/reach.go) | Provenance-Weighted HITS (`ComputeHITS`, `Authority/(1+Hub)`), Query-Seeded PPR (`ComputePPR`), 3-hop 역도달성 (`ComputeReachIndex`), 16-Landmark `ALTSearchPath` |
| **Core 오케스트레이터** | `internal/core/merge` | [orchestrator.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go) | `BuildCold`, `BuildIncremental` (Clean `58µs` 재사용 / `>40%` Churn Cold 폴백 / `file_deps` 역의존 클로저 + Shadow Generation 원자적 스왑) |
| **Core 검증기** | `internal/core/verify` | [verify.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/verify/verify.go), [verify_test.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/verify/verify_test.go) | 독립 컴파일러 진실 대조 `VerifyGeneration`, 증분==콜드 정합성 검증 `CompareCold`, 코어 역참조 금지 테스트 `TestCoreHasZeroFrontendImports` |
| **저장소 SQLite v2** | `internal/storage/sqlite` | [schema_v2.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/schema_v2.sql), [store.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/store.go), [blobs.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/blobs.go), [adapter.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/adapter.go), [migrate_from_v1.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/migrate_from_v1.go) | 18개 테이블 DDL (`WITHOUT ROWID`, 4개 복합 커버링 인덱스, `mmap=256MB`, `cache=64MB`), `CKB1` zlib+delta-varint 라인 오프셋, `BeginViewGen`/`PublishViewGen`, Strangler `LegacyReaderAdapter`, v1→v2 변환 `ImportFromLegacyDB` |
| **저장소 Vector Bridge** | `internal/storage/vector` | [embed.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/vector/embed.go), [bridge.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/vector/bridge.go) | 무외부서비스 256차원 `LocalHashEmbedder` (한글/CJK 2·3-gram 포함), 양방향 N:M `GetConstraintsForSymbols`, `SearchVectorKNN`, Continuous-α 융합 `FuseHybridWithMeta`, `ExtractDocConstraintsFromSource` |
| **정적 분석 CFG** | `internal/analysis/cfg` | [cfg.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/cfg/cfg.go), [go_cfg.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/cfg/go_cfg.go), [reaching.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/cfg/reaching.go) | 온디맨드 함수 내부 제어흐름 그래프 (`BuildGoCFG`), bitset 기반 `ReachingDefs` & Def-Use 체인, Postdominator |
| **정적 규칙 11종** | `internal/analysis/rules` | [analyzer.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/rules/analyzer.go), [rules_concur.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/rules/rules_concur.go), [rules_logic.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/rules/rules_logic.go), [rules_sec.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/analysis/rules/rules_sec.go) | Go 동시성 4종 + 논리/자원 4종 + 보안 Taint/Log/Overflow 3종 = 11대 결정론적 규칙 (`AnalyzeGoPackages`) |
| **검색 Trigram** | `internal/retrieval/trigram` | [index.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/trigram/index.go), [regex.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/trigram/regex.go) | Russ-Cox 스타일 3바이트 역색인 (`Add`, 대소문자 폴딩, Roaring/Varint 인코딩, 정규식 AST → `AND`/`OR` 트리그램 쿼리) |
| **질의 라우터** | `internal/retrieval/router` | [router.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/router/router.go) | `Classify`: 7종 `QueryKind`, 연속 `Alpha` (`0.30..0.85`), 한·영 키워드 기반 `NeedsSafetyCheck`/`NeedsRationale`, `ExtractedSymbols` |
| **컨텍스트 컴포저** | `internal/retrieval/composer` | [composer.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/composer.go), [cache.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/cache.go), [render.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/render.go) | 인메모리 `viewCache`, 5채널 `recallSeeds`, `shouldAbstain`, `ComposeContext`/`Locate`/`TraceFlow`/`ComputeImpact`/`VerifyLogic`/`GetRationale`/`WorkspaceInfo`, `renderBudgetedCard` |
| **MCP Wire & Facade** | `internal/mcp/wire`, `internal/mcp/facade` | [ckx1.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/mcp/wire/ckx1.go), [facade.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/mcp/facade/facade.go) | 무손실 탭 구분 직렬화 (`FormatCard`, `Encode`, `Decode`, `AnchorBody`), 7-Tool 읽기 전용 MCP Facade (`Register`, `BuildTools`) |
| **빌드 스코프 (Layer 0)** | `internal/scope/{golang,typescript,python,rust,java,cc}` | [golang/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/golang/scope.go), [typescript/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/typescript/scope.go), [python/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/python/scope.go), [rust/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/rust/scope.go), [java/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/java/scope.go), [cc/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/cc/scope.go) | `go list`, `tsconfig.json`, `pyproject.toml`/venv 제외, `Cargo.toml`/`cargo metadata`, Gradle/Maven, `compile_commands.json` 기반 정확 스코프·레이어·컴파일 플래그 추출 |
| **공통 프론트엔드/브리지** | `internal/frontends/treesitter`, `scipbridge`, `lspbridge` | [pool.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/treesitter/pool.go), [elide.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/treesitter/elide.go), [wire.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/scipbridge/wire.go), [importer.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/scipbridge/importer.go), [client.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/lspbridge/client.go), [router.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/lspbridge/router.go) | 크래시 격리 파서 풀, Salience AST Elider (`ElideBody`/`AnchorLines`), 순수 Go SCIP Protobuf 디코더(`ImportSCIP`), Lazy LRU JSON-RPC 2.0 LSP 라우터 (`MaxSessions=3`) |
| **언어별 Frontend** | `internal/frontends/{golang,typescript,python,rust,java,cc}` | [golang/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/golang/frontend.go), [golang/verifier.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/golang/verifier.go), [typescript/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/typescript/frontend.go), [python/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/python/frontend.go), [python/mro.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/python/mro.go), [rust/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/rust/frontend.go), [rust/rules.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/rust/rules.go), [java/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/java/frontend.go), [java/rules.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/java/rules.go), [cc/preparser.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/cc/preparser.go), [cc/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/cc/frontend.go), [cc/rules.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/cc/rules.go) | 7개 언어 Tier A(`ExtractFast`) + Tier B(`EnrichSemantic`) + 독립 `LanguageVerifier` + 언어별 결정론적 규칙(Python MRO, Rust Mutex-across-await, Java `synchronized` I/O, C/C++ `#ifdef` Preparse + `clangd`) |
| **교차 언어 링커** | `internal/frontends/linkers` | [proto_grpc.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/linkers/proto_grpc.go), [solidity_abi.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/linkers/solidity_abi.go), [cgo_ffi.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/linkers/cgo_ffi.go) | Proto/gRPC (`Go<->TS/Java`), Solidity ABI (`Sol<->Go abigen/TS ethers`), CGo FFI (`Go import "C"<->C extern`) + Proto/Sol Frontend |
| **평가 & CLI** | `eval/golden`, `cmd/cks/evalcli`, `cmd/graph` | [dataset.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/dataset.go), [scorer.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/scorer.go), [baseline_runner.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/baseline_runner.go), [multilang_runner.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/multilang_runner.go), [golden.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/cmd/cks/evalcli/golden.go), [mcp.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/cmd/graph/mcp.go) | 50건 봉인 데이터셋(`golden-dataset-v1.json`), 5축 채점기, 4-Arm 3반복 멀티랭 러너, `cks eval golden`, `ckg mcp --facade-v2` |

---

## 2. 핵심 데이터 흐름 따라가기 (End-to-End Code Walkthroughs)

### 흐름 A — 인덱싱 & 증분 리빌드 (`Scope` → `Merge` → `SQLite v2`)

**직관**: 왜 과거 증분 빌드는 실패하고, CKS v2의 증분 빌드는 **Cold 빌드와 100% 똑같은 결과(`TotalDiff=0`)** 를 0.5초 내에 낼까요? 비밀은 두 가지입니다.
1. **파일 단위 역의존 클로저(`file_deps`)**: A 파일을 고쳤을 때 A만 다시 파싱하면 A를 `import` 하던 B 파일의 호출 엣지가 낡아집니다. 따라서 역방향 BFS로 "영향받는 파일 집합(`DirtyClosure`)"을 정확히 계산합니다.
2. **Shadow Generation 격리(`view_gen` + `SymPKForGen`)**: 새 세대 `N+1` 데이터를 쓰는 동안 `SymPKForGen(viewGen, symbolID)` 가 세대 번호를 해시에 섞어 주므로, 기존 `active` 세대 `N` 의 행과 PK 충돌이나 `ON DELETE CASCADE` 삭제가 절대 일어나지 않습니다.

```mermaid
sequenceDiagram
  participant Caller as "Caller / evalcli"
  participant Scope as "ScopeExtractor"
  participant Orch as "merge.Orchestrator"
  participant FE as "LanguageFrontend (SPI)"
  participant Linker as "CrossLangLinker (SPI)"
  participant Score as "core/score"
  participant DB as "storage/sqlite (v2)"

  Caller->>Scope: "Extract(ctx, root, opts)"
  Scope-->>Caller: "BuildScope (Files, Layer, CompileArgs, SHA256)"
  Caller->>Orch: "BuildIncremental(ctx, scope, prevGen)"
  Orch->>DB: "buildConfigChanged / loadPrevFileBlobMeta"
  alt "0 files changed"
    Orch-->>Caller: "Route=clean (58us reuse)"
  else "churn > 40% or config changed"
    Orch->>Orch: "buildColdInternal (cold_fallback)"
  else "1..N files <= 40% churn"
    Orch->>FE: "Dependencies(ctx, scope)"
    Orch->>DB: "GetReverseFileDeps -> computeDirtyClosure"
    Orch->>DB: "BeginViewGen(prevGen, commitSHA, true)"
    Orch->>DB: "loadCleanPrevSlice (clean blobs/symbols/edges)"
    Orch->>FE: "ExtractFast (dirty files only)"
    Orch->>FE: "EnrichSemantic (scope, dirtyPaths)"
    Orch->>Linker: "Link(ctx, semUnits)"
    Orch->>Score: "ComputeHITS + ComputeReachIndex"
    Orch->>DB: "persistGeneration + RebuildSymbolFTS"
    Orch->>DB: "PublishViewGen(newGen) (atomic swap)"
  end
```

실제 코드에서 각 단계가 호출되는 지점은 다음과 같습니다:

1. **Layer 0 스코프 확정 (`ScopeExtractor.Extract`)**:
   - 예: Go는 [internal/scope/golang/scope.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/scope/golang/scope.go)가 `go list -json -e -deps` 를 호출해 빌드 태그(`BuildTags`), `CGO_ENABLED`, `Layer`(`production`/`test`/`generated`/`outside`), 외부 모듈 경계(`OutsideModules`)를 확정합니다.
2. **변화 감지 & Dirty Closure (`BuildIncremental`)**:
   - [orchestrator.go:L240-L366](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L240-L366)에서 `buildConfigChanged` 와 `file_blobs` 의 `SHA256`·`Layer`·`Language` 를 대조합니다.
   - 변경이 없으면 즉시 `Route = "clean"` 으로 이전 `prevGen` 을 재사용합니다.
   - 변경 비율(`churn`)이 `o.churnThreshold` (`0.40`) 를 초과하거나 빌드 설정이 바뀌면 자동으로 `buildColdInternal` (`"cold_fallback"`) 로 전환합니다.
   - 그렇지 않으면 `computeDirtyClosure` ([orchestrator.go:L608-L686](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L608-L686)) 가 이전 세대 `file_deps` 역방향 엣지(`GetReverseFileDeps`)와 새 스코프 `Dependencies()` 를 BFS로 결합해 재파싱 대상 `DirtyClosure` 를 산출합니다.
3. **3-Tier 파싱 및 Cross-Lang 링크**:
   - `runExtractFast` ([orchestrator.go:L1004-L1024](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L1004-L1024)) 가 dirty 파일에 대해 Tier A(`ExtractFast`, 밀리초 단위 AST/CST 골격 + `StmtFacts`)를 수집합니다.
   - `runSemanticAndDeps` ([orchestrator.go:L1026-L1082](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L1026-L1082)) 가 Tier B(`EnrichSemantic` — Go는 `go/packages`+`ssa`/`vta`+11대 규칙, 비-Go는 SCIP/LSP/언어별 규칙)를 실행합니다.
   - `runCrossLangLinkers` ([orchestrator.go:L1084-L1123](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L1084-L1123)) 가 `ProtoGRPCLinker`, `SolidityABILinker`, `CGoFFILinker` 를 순서대로 실행해 교차 언어 엣지를 합성합니다.
4. **그래프 조립 & 점수 계산 (`assembleGenerationGraph`)**:
   - [orchestrator.go:L1125-L1479](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L1125-L1479) 에서 Clean 슬라이스와 Dirty 결과를 병합하며, `identity.SymPKForGen(viewGen, id)` 로 세대 전용 PK를 부여합니다.
   - 이어서 [ComputeHITS](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/score/hits_ppr.go#L82-L210) (30회 반복, `Authority/(1+Hub)`), [ComputeReachIndex](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/score/reach.go#L129-L273) (D1/D2/D3 역도달성 + 16개 Farthest-First ALT 랜드마크), `buildFileTrigrams` (소문자 ASCII 3-byte 트리그램 + varint/roaring 포스팅)를 일괄 계산합니다.
5. **SQLite v2 저장 및 원자적 발행 (`PublishViewGen`)**:
   - [store.go:L259-L287](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/store.go#L259-L287) 의 `PublishViewGen` 이 단일 트랜잭션 안에서 기존 `active` 세대를 `'retired'` 로 내리고 `newGen` 을 `'active'` 로 올립니다. 도중에 어떤 에러라도 나면 `defer cleanupShadowGen(newGen)` ([orchestrator.go:L1513-L1537](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go#L1513-L1537)) 이 미완성 행만 깨끗이 지워 이전 서비스 세대를 무결하게 보호합니다.

---

### 흐름 B — Single-Turn `code_context` 질의 (`Facade` → `Router` → `Composer` → `CKX1`)

**직관**: 에이전트가 *"왜 결제 함수가 간헐적으로 데드락에 걸리나요?"* 라고 한 번만 물었을 때, 기존 도구는 `search_code` → `read_file` → `callers` → `constraints` 를 4~6턴 왕복하며 수만 토큰을 낭비했습니다. CKS v2는 **`code_context` 1회 호출** 안에서 검색·그래프·정적 경보·설계 제약·원본 줄번호 코드·AST 생략 이웃을 하나의 예산(기본 2,800 토큰, 평가 시 1,650 토큰) 안에 구조화해 돌려줍니다.

```mermaid
flowchart LR
  MCP["facade.Register: code_context"] --> CLS["router.Classify (QueryKind, Alpha, Safety/Rationale flags)"]
  CLS --> REC["composer.recallSeeds (5 Channels: Trigram / Exact / FTS5 / Safety / Vector KNN)"]
  REC --> FUSE["vector.FuseHybridWithMeta (Continuous-alpha)"]
  FUSE --> ABST{"shouldAbstain?"}
  ABST -->|"missing API"| OUT_ABST["# UNKNOWNS: ABSTAINED (CKX1)"]
  ABST -->|"found"| PPR["score.ComputePPR (2-3 hop) + selectCoreSymbols"]
  PPR --> NB["collectNeighborhood (VTA > CHA + ElideBody + RelatedTests)"]
  NB --> ALRT["collectCoreAlerts (safety_findings)"]
  ALRT --> CONS["collectConstraintsAndHistory (chunk_symbol_links N:M)"]
  CONS --> BODY["buildAnchoredBody + renderBudgetedCard"]
  BODY --> WIRE["wire.FormatCard -> CKX1 TextContent"]
```

실제 코드 경로를 따라가 봅시다:

1. **MCP Facade 진입점 ([facade.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/mcp/facade/facade.go))**:
   - `Register` 는 단 7개 읽기 전용 도구(`code_locate`, `code_context`, `code_flow`, `code_impact`, `code_verify_logic`, `code_rationale`, `code_workspace`)만 등록해 스키마 오버헤드를 **`3,296 B`** 이하로 유지합니다.
   - 기본 출력 포맷은 단일 `TextContent` 기반 `ckx1` 이며(`ContentBoth` 2× 중복 제거), `format="json"` 인자를 넘길 때만 JSON으로 직렬화합니다.
2. **질의 분류 & 연속 $\alpha$ 결정 ([router.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/router/router.go#L110-L206))**:
   - `Classify(query)` 가 정규식, 식별자 추출(`ExtractedSymbols`), 한·영 키워드를 검사해 `Kind` (`exact`, `regex`, `nl`, `multi_hop`, `root_cause`, `security`, `rationale`)와 Continuous-$\alpha$ (`0.30`~`0.85`), `NeedsSafetyCheck`, `NeedsRationale` 을 결정론적으로 산출합니다.
3. **5채널 후보 회수 & Continuous-$\alpha$ 융합 ([composer.go:L1302-L1424](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/composer.go#L1302-L1424))**:
   - **Channel A (Regex + Trigram)**: `vc.matchRegexViaTrigrams` 로 후보 파일을 수십 마이크로초 내로 추린 뒤 정규식 매칭.
   - **Channel B (Exact + 중의성 해소)**: `lookupSymbolCandidates` 가 `byID` → `byQName` → `bySimpleLow` + `resolvePromotedTargets` (임베딩 승격 메서드 추적)를 수행하고, 동일 이름 심볼이 충돌할 때 프로덕션 활동이 없는 데드/테스트 심볼을 `suppressedPKs` 로 억제합니다(예: `google:PairingCheck` vs `cloudflare:PairingCheck`).
   - **Channel C (Declaration-Only FTS5 + Body Overlap)**: `e.store.SearchSymbolFTS` 와 `scoreTokenOverlap` 으로 선언부·본문 식별자를 점수로 반영.
   - **Channel D (Safety Findings 채널)**: `cls.NeedsSafetyCheck` 일 때 `scoreSafetyFindingsChannel` 이 11대 규칙 ID(`LOCK_ORDER_INVERSION` 등)와 증상 키워드를 직접 매칭.
   - **Channel E (Vector KNN + N:M 링크)**: `e.bridge.SearchVectorKNN` 으로 `vector_chunks` 를 검색하고, `chunk_symbol_links` 를 타고 연결된 심볼에 `boost` 를 전달한 뒤 `vector.FuseHybridWithMeta` 로 정규화 융합합니다.
4. **Honesty Gate (`shouldAbstain`)**:
   - [composer.go:L1780-L1797](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/composer.go#L1780-L1797) 에서 정규식 매칭 0건, 후보 0건, 또는 `KindExact` 에서 추출된 식별자가 워크스페이스에 실존하지 않으면 추측하지 않고 즉시 `Abstained = true` (`# UNKNOWNS: ABSTAINED`)를 반환합니다.
5. **PPR 확장 · VTA/CHA 필터링 · Safety · N:M Rationale**:
   - 상위 8개 시드로 `score.ComputePPR` (2~3 hop, 프로덕션 전용)를 돌려 `selectCoreSymbols` 로 핵심 심볼(기본 최대 3개)을 선정합니다.
   - `collectNeighborhood` ([composer.go:L1891-L2056](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/composer.go#L1891-L2056)) 는 `EdgeDispatchesTo` 에 VTA/검증 엣지가 존재하면 CHA(`type_hierarchy`/`cha`) 폴백 엣지를 숨기고, 테스트 심볼은 `RelatedTests` 섹션으로 분리하며, 이웃 본문은 `buildElidedSummary` → [treesitter.ElideBody](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/treesitter/elide.go#L67-L100) 로 시그니처와 핵심 분기(락/쓰기/에러/반환)만 남깁니다.
   - `collectCoreAlerts` 와 `collectConstraintsAndHistory` ([composer.go:L2378-L2449](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/composer.go#L2378-L2449)) 가 `safety_findings` 경보와 `GetConstraintsForSymbols` 역조인(`constrains`, `motivates`, `changes` — `policy`/`adr`/`invariant`/`pr`)을 붙입니다.
6. **줄번호 앵커링 & 예산 트리밍 & CKX1 인코딩**:
   - `buildAnchoredBody` 가 `file_blobs` 에서 원문을 압축 해제해 `<line>| <src>` 형식으로 붙이고, `renderBudgetedCard` ([render.go:L18-L67](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/render.go#L18-L67)) 가 예산 초과 시 `RelatedTests` → `Relations` → `Bodies` → 미검증 `Constraints` → 낮은 심각도 `Alerts` 순으로 덜어낸 뒤 [wire.FormatCard](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/mcp/wire/ckx1.go#L251-L253) 로 CKX1 카드를 생성합니다.

---

### 흐름 C — 다중 언어 & Cross-Lang 확장 (`Pool` + `SCIP` + `LSP` + `7 Languages` + `3 Linkers`)

**직관**: Go는 표준 라이브러리에 `go/packages`·`ssa`·`vta` 가 내장되어 있지만, TypeScript·Python·Rust·Java·C/C++·Proto·Solidity 는 저마다 파서와 타입 시스템이 다릅니다. CKS v2는 **단일 파이프라인에 모든 언어를 억지로 구겨 넣지 않고**, 다음 3가지 공통 인프라 위에서 언어별 최선의 전략을 조합합니다.

1. **공통 인프라 3종**:
   - **Crash-Isolated `treesitter.Pool`** ([pool.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/treesitter/pool.go)): TS/TSX/JS/JSX 파싱 시 언어당 최대 8개 파서 풀(`DefaultMaxParsersPerLang=8`), 256 KiB 초과 대형 파일 동시 파싱 2개 제한(`DefaultHeavyGateLimit=2`), 5초 타임아웃, 패닉 복구(`recover`)로 단일 비정상 파일이 전체 색인을 죽이지 않게 격리합니다. 또한 `ElideBody` ([elide.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/treesitter/elide.go)) 는 Go/TS/JS/Py/Rust/C/C++/Java 전 언어의 이웃 함수 본문을 63.5%~86.6% 압축합니다.
   - **순수 Go `scipbridge`** ([wire.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/scipbridge/wire.go), [importer.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/scipbridge/importer.go)): `protoc` 코드 생성기나 외부 런타임 없이 `scip.Index` 바이너리를 직접 디코딩해 `TierCompilerVerified` (`5`) 등급의 `SemanticUnit` 으로 변환합니다.
   - **Lazy LRU `lspbridge`** ([client.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/lspbridge/client.go), [router.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/lspbridge/router.go)): `Content-Length` 프레이밍 기반 JSON-RPC 2.0 stdio 클라이언트와 `(language, root)` 기준 최대 3개 세션(`DefaultMaxSessions=3`)을 유지하는 LRU 라우터입니다. 로컬 환경에 `clangd`(`--background-index=false --log=error`)가 있으면 실제 `initialize` 핸드셰이크·심볼 보강을 수행하고, 언어 서버 바이너리가 없으면 `ErrServerUnavailable` 로 우아하게 폴백해 Tier A/SCIP/정적 규칙 분석을 멈추지 않습니다.

2. **7개 주력 언어 Frontend & 정적 규칙**:
   - **Go** ([golang/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/golang/frontend.go), [golang/verifier.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/golang/verifier.go)): `go/parser` (Tier A) + `go/packages`·`ssa`·`vta` + 11대 규칙 (Tier B).
   - **TypeScript / JavaScript** ([typescript/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/typescript/frontend.go)): `treesitter.Pool` + `tsconfig.json` path alias & barrel re-export 추적 + unawaited Promise/Prototype Pollution 규칙.
   - **Python** ([python/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/python/frontend.go), [mro.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/python/mro.go)): 들여쓰기 인식 파서 + `ComputeC3MRO` 다중 상속 선형화 + 데코레이터 바인딩 + `asyncio` 블로킹/SQLi/Pickle 규칙.
   - **Rust** ([rust/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/rust/frontend.go), [rust/rules.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/rust/rules.go)): `<Type as Trait>::method` 정규 식별자 + 매크로 호출 스캔 + `MUTEX_GUARD_HELD_ACROSS_AWAIT` / `UNSAFE_RAW_POINTER_OR_UNCHECKED_BOUNDS`.
   - **Java** ([java/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/java/frontend.go), [java/rules.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/java/rules.go)): 오버로드 시그니처(`#(...)`) + `@Override`·`@Service`/`@Autowired` DI 디스패치 + `SYNCHRONIZED_BLOCKING_IO` / `TAINT_SQLI_OR_UNSAFE_DESERIALIZATION`.
   - **C / C++** ([cc/preparser.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/cc/preparser.go), [cc/frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/cc/frontend.go), [cc/rules.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/cc/rules.go)): `compile_commands.json` 의 `-D`/`-I` 플래그로 비활성 `#ifdef` 분기를 공백 치환(`len(Output)==len(src)`, **줄번호 드리프트 0**)한 뒤 파싱하고, 실 `/usr/bin/clangd` 핸드셰이크 보강 + `GOTO_CLEANUP_RESOURCE_LEAK`, `BUFFER_OVERFLOW_OR_UAF`, `CPP_RAII_LOCK_SCOPE_OR_ABBA`, `CPP_DANGLING_VIEW_OR_USE_AFTER_MOVE` 를 탐지합니다.

3. **3종 Cross-Language Linkers (`internal/frontends/linkers`)**:
   - [ProtoGRPCLinker](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/linkers/proto_grpc.go): `.proto` `rpc` 선언 ↔ Go `*Server` 구현(`EdgeServes`) 및 TS/Java gRPC 클라이언트(`EdgeRequests`).
   - [SolidityABILinker](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/linkers/solidity_abi.go): `.sol` 컨트랙트·함수·이벤트 ↔ Go `abigen` 바인딩 및 TS `ethers`/`viem` 호출(`EdgeBindsTo`, `EdgeCalls`).
   - [CGoFFILinker](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/frontends/linkers/cgo_ffi.go): Go `import "C"` 의 `C.<funcName>(...)` 호출 ↔ C `c:extern:<funcName>` 선언(`EdgeLinksTo`, `EdgeCalls`, `dispatch_kind="cgo_ffi"`).

---

## 3. 실측 벤치마크 진화표 (Wave 0 → Wave 4D)

모든 수치는 추측이 아닌 저장소에 커밋된 JSON 측정 파일 및 감사 기록에서 직접 추출한 실측치입니다.

### 3.1 단계별 진화 요약 (Wave 0 → 1 → 2C → 3 → 4D)

| 단계 | 평가 범위 / 조건 | 핵심 지표 변화 (실측) | 근거 파일 / 기록 |
|---|---|---|---|
| **Wave 0 (Baseline v0)** | Track A Go `dev+tune` 15건 (38파일, Schema 1.47, `ContentBoth`) | `AvgTokens/Turn = 4,687.8`, `ContentBoth = 2.0005×`, DB `1,662,976 B` (`43,762 B/file`), `CoreRecall = 0.9000`, `NoiseExcl = 0.6250`, `AlertF1 = 0`, `ConstraintAdh = 0.8750` | [baseline-v0.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/baseline-v0.json) |
| **Wave 1 (Quick Wins)** | Track A Go `dev+tune` 15건 (`ContentText`) + 단위 벤치마크 | `AvgTokens/Turn = 2,342.47` (**−50.03%**), `ContentBoth = 1.0000×`, `CKX1` 바이트 **−29.8%** / 토큰 **−51.1%**, `Elide` **63.5%~86.6%** 압축, `Trigram` 1,500문서 **40µs** (`search_code` **13.4µs**) | [wave1-eval.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/wave1-eval.json), [05 체크리스트](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/05-master-implementation-checklist.md#L25-L33) |
| **Wave 2 (2A + 2B + 2C)** | SQLite v2 + `reach_index` + 11대 규칙 + Go 1단계 게이트 (15건) | v1→v2 DB 크기 **−66.22%** (`1.67MB→563KB`), `reach_index` `256~425ns`, ALT A* **`9.81×` 탐색 축소**, 11대 규칙 Go **F1=1.000** (`TP=12, FP=0`), 7-Tool 스키마 `3,296 B`, **`1,762.5 tok/turn` (−62.4%)**, `CoreRecall = 0.9333`, `NoiseExcl = 1.0000`, `AlertF1 = 0.8750`, `ConstraintAdh = 1.0000`, `code_impact` p95 **`0.219ms`** | [05 체크리스트](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/05-master-implementation-checklist.md#L35-L42) |
| **Wave 3 (SPI & 증분)** | Hexagonal SPI + `CompareCold` 4종 변이 + 역참조 감시 | `BuildCold = 451ms`, Clean 재사용 `58µs`, 1파일 증분 **`485ms`** (`≤2.0s`), 4종 변이 `CompareCold TotalDiff = 0`, 코어 역참조 `0`건 | [verify_test.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/verify/verify_test.go#L110-L289) |
| **Wave 4D (초기 릴리스)** | **전 50건 × 4-Arm × 3회 반복** (92파일, DB `1,212,416 B` = `13,178 B/file`) | **7개 언어 Verifier 전원 `CallRecall = 1.0000` (`missing=0, misresolved=0`)**, `GT-XL-07` `CompareCold total_diff = 0`, `all_50` Arm 3 `CoreRecall = 0.8707`, `RequiredEdgeRecall = 0.2778`, `AlertF1 = 0.9167`, `ConstraintAdh = 0.9167`, `Abstention = 1.0000`, `Halluc = 0`, `1,205.3 tok/turn`, `p95 = 3.8397ms` | [final-release-eval-v2.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/final-release-eval-v2.json) |
| **Fine-Tuning 병합 (`tune` → `feat`)** | **동일 50건 × 4-Arm × 3회 반복** (`scorer.go`·`golden-dataset-v1.json`·`fixtures` 무변경, `Auditor T: PASS`) | `all_50` Arm 3 `CoreRecall` **`0.8707 → 0.9235`**, `RequiredEdgeRecall` **`0.2778 → 0.6185` (2.23×)**, `NoiseExcl` **`0.7692 → 0.8462`**, `PassedBudget` **`0.74 → 0.80`**, **블라인드 `holdout_21` `CoreRecall = 0.8958` (≥0.88 돌파) · `EdgeRecall = 0.4412` (2.50×)**, Go 1단계 `RequiredEdgeRecall` **`0.6429 → 0.7857`** | [final-release-eval-v2-tuned.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/final-release-eval-v2-tuned.json) |

### 3.2 Wave 4D 4-Arm Ablation 상세 (`all_50` 및 봉인 `holdout_21`, 3회 반복 평균)

| 지표 | Arm 0 (`rg+Read`) `all_50` | Arm 1 (`Vector-Only`) `all_50` | Arm 2 (`Graph-Only`) `all_50` | **Arm 3 (`CKS v2 Hybrid`) `all_50`** | **Arm 3 `holdout_21` (봉인)** |
|---|---:|---:|---:|---:|---:|
| **SingleTurnCoreRecall** | `0.1088` | `0.3963` | `0.8435` | **`0.8707`** | `0.8167` |
| **RequiredEdgeRecall** | `0.0000` | `0.0000` | `0.2556` | **`0.2778`** | `0.1765` |
| **Exact R@1** | `0.0000` | `0.3846` | `0.4615` | **`0.4615`** | `0.0000` (참고: holdout exact 해당 케이스) |
| **RegexLineRecall** | `1.0000` | `0.0000` | `1.0000` | **`1.0000`** | `1.0000` |
| **NoiseExclusion** | `0.7308` | `0.7692` | `0.7692` | **`0.7692`** | **`1.0000`** |
| **CitationHallucinations** | `0` | `0` | `0` | **`0`** | **`0`** |
| **LogicAlertF1 / HazardRecall** | `0.0000` / `0.0000` | `0.0000` / `0.0000` | `0.9167` / `0.9167` | **`0.9167` / `0.9167`** | **`0.8000` / `0.8000`** |
| **ConstraintAdherence** | `0.8333` | `0.9167` | `0.8333` | **`0.9167`** | `0.7500` |
| **AbstentionAccuracy** | `1.0000` | `0.0000` | `1.0000` | **`1.0000`** | **`1.0000`** |
| **AvgTokens / Turn** | `1,070.2` | `458.08` | `1,127.24` | **`1,205.3`** | `1,099.95` |
| **TokenRatioVsRG** | `1.0000` | `0.4280` | `1.0533` | `1.1262` | `1.0156` |
| **Query p95 Latency (ms)** | `0.3760` | `0.3877` | `3.5647` | **`3.8397`** | **`3.8397`** |
| **PassedBudgetRate** | `0.0400` | `0.3000` | `0.6600` | **`0.7400`** | **`0.7143`** |

**7개 언어 독립 컴파일러/구조 검증(`language_verifiers`) 및 증분 Parity(`incremental_parity`)**:
- `go`: `184/184` decls, `225/225` static calls, `CallRecall = 1.0000`
- `c`: `14/14` decls, `16/16` calls, `CallRecall = 1.0000` · `cpp`: `19/19` decls, `6/6` calls, `CallRecall = 1.0000`
- `java`: `25/25` decls, `16/16` calls, `CallRecall = 1.0000` · `py`: `15/15` decls, `6/6` calls, `CallRecall = 1.0000`
- `rs`: `17/17` decls, `9/9` calls, `CallRecall = 1.0000` · `ts`: `13/13` decls, `3/3` calls, `CallRecall = 1.0000`
- `GT-XL-07` (`incremental_parity`): 증분 `163.16 ms` vs 콜드 `161.104 ms`, `total_diff = 0` (`missing_symbols=0, extra_symbols=0, missing_edges=0, extra_edges=0`)

### 3.3 미세 튜닝(`tune/cks-v2-edge-recall-and-budget`) 병합 전·후 실측 대조

`dev_11` + `tune_18`(29건)만 진단해 구조 결함(`renderBudgetedCard` 트리밍 순서, CKX1 9-필드 `src_qname`, `reach_index` 교차언어/배럴 엣지 확장, Go 임베디드/레지스트리/채널·Proto 4-hop·Rust 락/대기 엣지, 일반화 해소)을 수정하고 `Auditor T (VERDICT: PASS)` 통과 후 **동일한 50건 4-Arm 3회 반복 평가**를 실행한 결과입니다([final-release-eval-v2-tuned.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/final-release-eval-v2-tuned.json)).

| 지표 (`arm3_cks_v2_hybrid`, 3회 평균) | `dev_11` (전 → 후) | `tune_18` (전 → 후) | **블라인드 `holdout_21` (전 → 후)** | **`all_50` (전 → 후)** |
|---|---:|---:|---:|---:|
| **SingleTurnCoreRecall** | `1.0000 → 0.9697` | `0.8519 → 0.9259` (**+7.4%p**) | **`0.8167 → 0.8958` (+7.9%p, ≥0.88 돌파)** | **`0.8707 → 0.9235` (+5.3%p)** |
| **RequiredEdgeRecall** | `0.3182 → 0.8485` (**+53.0%p**) | `0.3529 → 0.6471` (**+29.4%p**) | **`0.1765 → 0.4412` (+26.5%p / 2.50×)** | **`0.2778 → 0.6185` (+34.1%p / 2.23×)** |
| **NoiseExclusion** | `0.5000 → 0.6667` (**+16.7%p**) | `1.0000 → 1.0000` | **`1.0000 → 1.0000`** | **`0.7692 → 0.8462` (+7.7%p)** |
| **PassedBudgetRate** | `0.7273 → 0.7273` | `0.7778 → 0.8889` (**+11.1%p**) | **`0.7143 → 0.7619` (+4.8%p)** | **`0.7400 → 0.8000` (+6.0%p)** |
| **LogicAlertF1 / HazardRecall** | `1.0000` / `1.0000` | `1.0000` / `1.0000` | `0.8000 → 0.7333` / `0.8000 → 0.8000` | `0.9167 → 0.8889` / `0.9167 → 0.9167` |
| **ConstraintAdherence / Abstention** | `1.0000` / `1.0000` | `1.0000` / `1.0000` | **`0.7500` / `1.0000`** | **`0.9167` / `1.0000`** |
| **CitationHallucinations** | `0` → **`0`** | `0` → **`0`** | **`0` → `0`** | **`0` → `0`** |
| **AvgTokens / Query p95 (ms)** | `1,364 → 1,414` / `8.74ms` | `1,231 → 1,382` / `6.95ms` | `1,100 → 1,133` / `7.85ms` | `1,205 → 1,285` / `7.85ms` |
| **7개 언어 Verifier / `CompareCold`** | — | — | — | **7/7 `CallRecall=1.0000`, `TotalDiff=0`** |

### 3.4 마이크로 픽스처 실측에서 드러난 정직한 한계와 트레이드오프

최종 평가 수치를 투명하게 해석하려면, **왜 일부 지표가 설계 목표치와 차이를 보이는지** 실제 코드를 보고 정확히 짚어야 합니다.

1. **`RequiredEdgeRecall` 대폭 개선과 남은 트레이드오프**:
   - 초기 Wave 4D에서는 [render.go:L30-L65](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/render.go#L30-L65) 가 `Bodies` 보다 `Relations` 를 먼저 잘라내 `RequiredEdgeRecall` 이 `0.2778` 에 머물렀으나, 미세 튜닝 병합으로 이차 `Bodies` 를 먼저 압축하고 CKX1 9-필드 `src_qname` 및 교차언어/배럴/임베디드 엣지를 보강해 **`all_50 = 0.6185` (2.23×), `holdout_21 = 0.4412` (2.50×), Go 1단계 15건 = `0.7857`** 까지 끌어올렸습니다.
   - 반면 공유 필드 공동작성자 경보 확장이 인접 실경보를 함께 노출하면서 `holdout_21` 의 `HazardRecall(0.8000)` 은 유지되었으나 `LogicAlertF1` 이 `0.8000 → 0.7333` 으로 소폭 하락했습니다(반오염 원칙에 따라 블라인드 `holdout` 개봉 이후 추가 수정 없이 원본 실측치를 그대로 보존).
2. **합성 마이크로 픽스처에서 `TokenRatioVsRG = 1.20` 대인 이유**:
   - 50개 케이스가 의존하는 92개 파일은 파일당 수십~백여 줄짜리 **소형 합성 픽스처**입니다.
   - [multilang_runner.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/multilang_runner.go) 에서 `Arm 0 (rg+Read)` 는 자연어/한국어 증상 질의 등에서 정규식이 0건 매칭되면 **`tokens = 0`** 을 기록하고, 매칭되어도 소형 파일(최대 120줄)만 읽기 때문에 평균이 `1,070.2 tok` 으로 매우 낮아집니다(대신 `CoreRecall = 0.1088`, `PassedBudgetRate = 0.04`).
   - 반면 Arm 3 는 CKX1 카드 헤더·핵심 본문·관계·안전 경보·제약 섹션을 일관되게 채워 `1,284.8 tok` (`passed_budget_rate = 0.80`)을 사용합니다. 500~1,000줄 이상 대형 파일이 많은 실제 저장소에서는 `rg+Read` 가 수만 토큰으로 폭증하는 반면 `CKX1` 은 `budgetTokens` 상한에 고정됩니다.
3. **Holdout 21건의 반오염 원칙 준수**:
   - `holdout_21` 은 `CoreRecall = 0.8958` 로 최종 합격선(`≥ 0.88`)을 돌파했고 `Hallucinations = 0`, `Abstention = 1.0000`, `NoiseExclusion = 1.0000` 을 달성했습니다. 남은 `ConstraintAdherence = 0.7500` 개선 과제는 향후 실험 시 해당 케이스를 `tune` 으로 강등한 뒤 신규 `holdout` 을 추가하는 반오염 프로토콜을 따릅니다.

---

## 4. 직접 실행해 보는 CLI & 테스트 치트시트

저장소 루트(`/Users/wm-it-25_0220/Work/github/knowledge-system`)에서 바로 실행할 수 있는 검증·평가·서버 기동 명령어입니다.

### 4.1 50건 4-Arm 3회 반복 Golden 평가 실행 (`cks eval golden`)

[cmd/cks/evalcli/golden.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/cmd/cks/evalcli/golden.go) 에 통합된 CLI로 전체 50건 또는 특정 split(`dev`, `tune`, `holdout`)을 평가합니다.

```bash
# 전체 50건 × 4-Arm × 3회 반복 실행 및 리포트 JSON 저장
go run ./cmd/cks eval golden \
  --dataset eval/golden/golden-dataset-v1.json \
  --fixtures eval/golden/fixtures \
  --splits all \
  --repeats 3 \
  --output /tmp/release-eval-v2.json

# 개발 중 holdout을 건드리지 않고 dev+tune만 빠르게 1회 점검
go run ./cmd/cks eval golden \
  --splits dev,tune \
  --repeats 1 \
  --output -
```

### 4.2 7-Tool Compact CKX1 MCP 서버 기동 (`ckg mcp --facade-v2`)

[cmd/graph/mcp.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/cmd/graph/mcp.go#L62-L170) 는 `--facade-v2` 플래그가 주어지면 `<graph>/graph_v2.db` (없으면 `graph.db`)를 읽기 전용(`OpenReadOnly`)으로 열어 `facade.Register` 기반 7-Tool CKX1 서버를 stdio로 실행합니다.

```bash
# SQLite v2 기반 7-Tool Compact CKX1 MCP 서버 실행
go run ./cmd/graph mcp \
  --graph /path/to/.ckg-data \
  --facade-v2
```

### 4.3 Wave별 단위/통합 테스트 (`go test -race`) & 아키텍처 게이트

```bash
# 1) Hexagonal Core 경계 검사 + 증분==콜드 CompareCold (4종 변이) + Go 컴파일러 진실 검증
go test -v -race ./internal/core/verify/... -run 'TestCoreHasZeroFrontendImports|TestCompareCold_IncrementalEqualsCold|TestVerifyGeneration_GoGolden'

# 2) Wave 2: SQLite v2 스키마/변환, Vector Bridge, CFG + 11대 규칙, Router/Composer, CKX1/Facade
go test -race ./internal/storage/... ./internal/analysis/... ./internal/retrieval/... ./internal/mcp/...

# 3) Wave 3: Core 모델, 식별자, SPI, 랭킹(HITS/PPR/ALT), Merge 오케스트레이터, Go 스코프/프론트엔드
go test -race ./internal/core/... ./internal/scope/golang/... ./internal/frontends/golang/...

# 4) Wave 4: Tree-sitter Pool/Elider, SCIP/LSP 브리지, 다중 언어(TS/Py/Rust/Java/C/C++), Cross-Lang Linkers
go test -race ./internal/scope/... ./internal/frontends/...

# 5) Golden 데이터셋 무결성(Holdout SHA-256 봉인) 및 채점기 테스트
go test -race ./eval/golden/...
```
