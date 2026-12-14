# 04. 컴파일러 SPI, 다중 언어 확장 및 의존성 증분 빌드

> **이 문서의 목표**: 왜 현행 `knowledge-system`은 Go 외 언어(TS/Sol/Proto)에서 이름 충돌·오연결이 발생했고 왜 증분 빌드를 폐기할 수밖에 없었는지 이해하고, **Hexagonal SPI · Universal SymbolID v2 · 3-Tier Pipeline · CHA vs SSA/VTA · SCIP Bridge · Lazy LRU LSP · C/C++ `#ifdef` PreParser · Cross-Language Linker · `file_deps` 증분 빌드** 를 완벽히 익힙니다.

---

## 1. 직관적 배경: 언어마다 바퀴를 다시 발명하지 않는 법

현행 [language_runners.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/language_runners.go#L155-L255)와 [buildpipe/pipeline.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/pipeline.go#L216-L253)를 보면:
- Go는 `go/packages` + `go/types` + SSA/VTA까지 깊게 구현되어 있지만, 그 파이프라인이 `buildpipe` 코어에 단단히 얽혀 있습니다.
- 반면 TypeScript, Solidity, Proto는 이름 기반 매칭이나 `MakeID`의 짧은 이름(`pkg.Name`)에 의존해 동명이인 패키지가 있으면 잘못된 심볼로 엣지가 쏠리는 결함이 발생했습니다([DIRECTION-REVIEW-2026-11-13.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/DIRECTION-REVIEW-2026-11-13.md#L88-L98)).
- 여기에 Python, Rust, C, C++, Java까지 추가하려고 기존 방식대로 코어에 언어별 분기를 넣으면 **복잡도가 $N$배로 폭발**합니다.

---

## 2. Hexagonal Architecture & SPI (Ports and Adapters)

**Hexagonal Architecture(육각형 아키텍처)** 의 핵심 규칙은 단 하나입니다: **"도메인 코어(그래프 병합·저장·점수·검증)는 절대로 특정 언어 패키지(`golang`, `typescript`, `rust`)를 `import`하지 않는다."**

대신 코어는 `pkg/spi` ([02 설계서 §3.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L120-L183))에 **4개의 순수 Go 인터페이스(SPI: Service Provider Interface)** 만 정의하고, 각 언어 프런트엔드가 이 계약에 맞춰 플러그인처럼 끼워집니다.

```mermaid
flowchart LR
  CORE["Hexagonal Graph Core (model, identity, merge, score, verify)"]
  SPI["SPI Contracts (ScopeExtractor, LanguageFrontend, OnDemandAnalyzer, LanguageVerifier)"]
  CORE --> SPI
  GO["GoFrontend (go/packages, SSA/VTA)"] -.->|"구현"| SPI
  SCIP["SCIPBridgeFrontend (TS, Py, Rust, Java)"] -.->|"구현"| SPI
  LSP["LSPBridgeFrontend (clangd, pyright, jdtls)"] -.->|"구현"| SPI
```

| SPI 인터페이스 | 역할 (쉽게 이해하기) | `BuildScope`가 왜 중요한가? |
|---|---|---|
| **`ScopeExtractor`** | *"이번 빌드에 진짜 컴파일되는 파일이 무엇인가?"* 를 추출 (`go list -deps -json`, `compile_commands.json`, `cargo metadata`, `tsc --listFilesOnly`) | `linux/amd64` + `cgo=1` 빌드에서 맥OS용 파일이나 미사용 `//go:build` 파일을 그래프에서 **완벽히 배제**해 오탐 방지 ([CKG-STRUCTURE.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/graph/CKG-STRUCTURE.md#L76-L84)) |
| **`LanguageFrontend`** | `ExtractFast`(Tier A, 파일 1개 밀리초 골격) + `EnrichSemantic`(Tier B, 컴파일러/LSP/SCIP 정밀 해석) + `Dependencies()`(증분 무효화용 역의존성) | 코어가 언어 내부 사정을 몰라도 동일한 `FastUnit` / `SemanticUnit` 레코드만 받아 저장 |
| **`OnDemandAnalyzer`** | DB에 Statement를 쌓지 않고 질의 시점에만 `BuildCFG`, `ReachingDefs`, `AnalyzeSafetyLiveness` 실행 | DB 76.8% 비대화를 막으면서 정밀 분석 유지 |
| **`LanguageVerifier`** | 프런트엔드와 독립된 컴파일러 참값(`go/types`, `tsc`, `clangd` 등)을 스트리밍(`ComputeTruth`)해 그래프 누락·오연결 0건 검증 | 데이터 결함 상태에서 에이전트 평가하는 참사 방지 |

---

## 3. Universal `SymbolID` Grammar v2 (EBNF)

### 3.1 왜 기존 ID 전략이 충돌했는가?
현행 연구 기록([DIRECTION-REVIEW-2026-11-13.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/DIRECTION-REVIEW-2026-11-13.md#L88-L98), [ACCURACY-ROADMAP.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/ACCURACY-ROADMAP.md#L142-L143))에 따르면 실제 대형 Go 코드에서 다음 세 가지 충돌이 터졌습니다.
1. **동명 패키지 충돌**: `crypto/bn256/google`과 `crypto/bn256/cloudflare`가 둘 다 `package bn256`을 선언해, 짧은 이름 `bn256.PairingCheck` 검색 시 한쪽이 다른 쪽을 집어삼켰습니다.
2. **지역 타입 섀도잉**: `core/genesis.go`의 패키지 수준 `struct Genesis`로 가야 할 140개 참조가, 생성 코드 `core/gen_genesis.go`의 `MarshalJSON` 함수 안에 선언된 지역 `type Genesis struct`로 잘못 연결되었습니다.
3. **다중 언어 특유 충돌**: Go의 한 패키지 안 여러 파일에 흩어진 `init()` 함수, C의 파일 내부 `static` 함수, C++/Java의 오버로드 함수(`foo(int)` vs `foo(string)`).

### 3.2 단일 EBNF 문법으로 구조적 충돌 차단

Option C는 [02 설계서 §2.2](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L60-L78)에서 다음 EBNF 문법을 전역 유일 키(`symbols.symbol_id`)로 강제합니다.

```ebnf
symbol_id    = lang ":" module_id ":" symbol_path [ "#" overload_sig ] [ "@" local_disamb ] ;
lang         = "go" | "py" | "ts" | "js" | "rs" | "c" | "cpp" | "java" | "sol" | "proto" ;
module_id    = import_or_crate_or_tu_path [ "@" ext_version ] ;
symbol_path  = container { "." member } ;
overload_sig = canonical_param_types ;                 (* C++, Java, Solidity 오버로드 구분 *)
local_disamb = file_rel ":" decl_ordinal_or_rel_line ; (* Go init(), C static, 클로저, 로컬 *)
```

- **실제 생성 예시**:
  - Go 패키지 충돌 차단: `go:fixture/crypto/bn256/google:PairingCheck` vs `go:fixture/crypto/bn256/cloudflare:PairingCheck`
  - Go 다중 `init()`: `go:github.com/org/repo/core:init@core/init_metrics.go:1`
  - C 내부 `static` 함수: `c:tu:crypto/sha256.c:compress_block` (Translation Unit 경로 포함!)
  - C++/Java 오버로드: `cpp:net::Router::dispatch#(const Request&,Response&)`
  - 로컬 변수/타입 (함수 전체가 위아래로 이동해도 불변!): `<ownerID>#local:<name>@+<rel_line>`

---

## 4. 3-Tier Language Pipeline & Provenance 계층

모든 엣지에는 "이 연결을 누가 얼마나 확실하게 증명했는가?"를 나타내는 **5단계 근거 등급(`ProvenanceTier`)** 이 붙습니다([02 설계서 §3.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L129-L138)).

```mermaid
flowchart LR
  T1["Tier A: Tree-sitter CST (<50ms/file)"] -->|"Provenance=2 (ASTStructural)"| MERGE["Hexagonal Core Merge"]
  T2["Tier B: Compiler / VTA / LSP / SCIP"] -->|"Provenance=4~5 (StaticFlow / CompilerVerified)"| MERGE
  T3["Independent Verifier (ComputeTruth)"] -->|"missing=0, misresolved=0 검증"| MERGE
```

- **Tier A (빠른 구조 골격, `<50ms/file`)**: Tree-sitter CST로 선언·직접 호출·import·`file_blobs`·`file_trigrams`를 즉시 뽑습니다. 외부 컴파일러가 없어도(Graceful Degradation) 검색과 기본 탐색이 즉시 동작합니다.
- **Tier B (컴파일러급 정밀 보강)**: Go는 인프로세스 `go/types` + SSA/VTA, 타 언어는 `scipbridge` 또는 `lspbridge`로 엣지 신뢰도를 `TierCompilerVerified(5)` 또는 `TierStaticFlow(4)`로 승격시킵니다.
- **Verifier**: 프런트엔드와 독립된 참값 대조기로 `missing = 0`, `misresolved = 0`을 검증합니다.

---

## 5. CHA vs SSA/VTA: 왜 VTA가 미사용 Mock 구현체를 걸러내는가?

객체지향이나 인터페이스 기반 코드에서 가장 골치 아픈 문제가 **동적 디스패치(Dynamic Dispatch)** 입니다. 아래 Go 코드를 봅시다([03 평가규격 §4 Fixture 2](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/03-golden-test-dataset-spec.md#L66-L81)):

```go
type Engine interface { VerifyHeader(height uint64) error }

type LiveBFT struct{}
func (LiveBFT) VerifyHeader(h uint64) error { return checkQuorum(h) }

type UnusedMockEngine struct{} // 테스트/레거시용으로만 존재, main에서 절대 생성 안 됨!
func (UnusedMockEngine) VerifyHeader(h uint64) error { return nil }

func Run(e Engine) {
    e.VerifyHeader(10) // <- 이 호출점은 런타임에 누구를 부르는가?
}
```

### CHA (Class Hierarchy Analysis)의 실패
CHA는 *"타입 정의상 `Engine` 인터페이스를 만족하는 모든 구조체"* 를 연결합니다.
- `Engine` 같은 넓은 인터페이스(예: `io.Reader`, `error.Error()`)를 구현한 타입이 200개라면, `e.VerifyHeader(10)` 호출점 하나에 200개짜리 거짓 `dispatches_to` 엣지가 생기고 `UnusedMockEngine` 같은 미끼가 검색 결과를 뒤덮습니다.

### SSA + VTA (Variable Type Analysis)의 해결 원리
[dispatch.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/parse/golang/dispatch.go#L27-L45)가 사용하는 SSA/VTA는 두 단계로 작동합니다:
1. **SSA (Static Single Assignment)**: 모든 변수가 딱 한 번만 대입되도록 중간 표현(IR)을 정규화하여 값의 흐름(Def-Use)을 명확히 만듭니다.
2. **VTA (Variable Type Analysis)**: 프로그램 시작점(`main`, exported 엔트리)에서 **실제로 생성되어 변수·파라미터·인터페이스 슬롯으로 흘러 들어간 구체 타입(Concrete Type)** 들만 그래프를 따라 전파(Propagate)합니다.
   - `main`에서 `Run(LiveBFT{})`만 호출되고 `UnusedMockEngine{}`이 한 번도 `Engine` 변수로 흐르지 않았다면, VTA는 `e.VerifyHeader(10)` → `LiveBFT.VerifyHeader`만 `static_flow:vta` (`Provenance=4`)로 연결하고 `UnusedMockEngine`은 깔끔하게 배제합니다!
   - 실제 `go-stablenet` 측정에서 VTA 도입만으로 인터페이스 호출이 구현체에 닿는 수가 **0 → 3,715 / 3,793** 으로 뛰었습니다([GRAPH-MCP-AGENT-EVAL-2026-11-20.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/GRAPH-MCP-AGENT-EVAL-2026-11-20.md#L72)).

---

## 6. 다중 언어 고속 확장의 4대 엔지니어링 기법

### 6.1 SCIP Protobuf Bridge (`scipbridge`) — 1회 투자로 6개 언어 돌파
**SCIP (SCIP Code Intelligence Protocol)** 는 Sourcegraph가 만든 표준 코드 인덱스 포맷(Protobuf)입니다. 각 언어 생태계에는 이미 컴파일러 팀이나 커뮤니티가 유지보수하는 공식 SCIP 인덱서(`scip-typescript`, `scip-python`, `rust-analyzer scip`, `scip-java`, `scip-clang`, `scip-dotnet`)가 있습니다.
- **전략적 레버리지**: 언어마다 수천 줄짜리 타입 해석기를 직접 짜는 대신, **단일 `scipbridge` Protobuf 디코더 1개**만 구현해 SCIP의 심볼 정의·참조·문서·시그니처를 `SymbolID v2`와 `SemanticUnit`으로 변환합니다. 수개월 걸릴 다중 언어 Tier B 구축을 **수주 내**로 단축하는 핵심 무기입니다([02 설계서 §3.2](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L234)).

### 6.2 Lazy LRU LSP Router (`lspbridge`)
SCIP 인덱스가 없거나 로컬 편집 중 실시간 타입 해석이 필요할 때는 `clangd`, `pyright`, `tsgo`, `rust-analyzer`, `jdtls` 같은 LSP 서버에 질의합니다.
- **문제**: LSP 서버는 각각 수백 MB~수 GB의 RAM을 먹기 때문에 6개를 동시에 상시 구동하면 로컬 개발 머신이 OOM(메모리 부족)으로 멈춥니다.
- **해법**: 실제로 해당 언어 파일이 편집/질의될 때만 프로세스를 **지연 기동(Lazy Spawn)** 하고, **LRU (Least Recently Used) 캐시**로 오래 안 쓴 언어 서버는 자동 종료(Evict)하며 `heavyGate`로 동시 실행 수를 제한합니다.
- **기본값은 꺼짐**: 언어 서버는 저장소의 코드를 실행할 수 있습니다(rust-analyzer의 `build.rs`·proc-macro, jdtls의 Gradle/Maven import 등). 그래서 `cks build`·`cks reindex`와 SDK는 언어 서버를 띄우지 않고(`--lsp=off`), 이때 각 언어는 Tier A 결과와 그 provenance를 그대로 씁니다.
- **켤 때(`--lsp=on`)**: 서버 바이너리는 저장소 밖에서만 찾고, 환경 변수는 허용 목록으로 다시 만들며, `HOME`·XDG·`TMPDIR`·작업 디렉터리는 세션마다 만든 임시 디렉터리를 씁니다. 서버마다 코드 실행을 끄는 설정을 보냅니다. 자세한 목록은 [graph architecture](../graph/ARCHITECTURE.md#language-server-enrichment---lsp)에 있습니다.

### 6.3 C/C++ 오프셋 보존 `#ifdef` PreParser
C/C++ 코드에는 `#ifdef CONFIG_EVM ... #else ... #endif` 같은 전처리기 분기가 가득합니다.
- **함정**: 일반 C 전처리기(`gcc -E`)를 돌리면 매크로가 확장되고 `#include`가 수천 줄 삽입되면서 **원본 파일의 줄번호와 바이트 오프셋이 완전히 망가집니다!** 그러면 `file_blobs[start_byte:end_byte]` 슬라이싱도, `812| ` 줄번호 앵커링도 전부 어긋납니다.
- **해법**: 오프셋 보존 `PreParser`는 비활성 `#ifdef` 분기의 코드나 지시자를 삭제하는 대신 **같은 길이의 공백(스페이스)과 줄바꿈(`\n`)으로 치환(마스킹)** 합니다. 덕분에 Tree-sitter 파서가 구문 오류 없이 통과하면서도 모든 토큰의 **원본 바이트·줄 위치가 1바이트 오차 없이 100% 보존**됩니다.

### 6.4 Cross-Language Linkers (언어 경계 연결)
마이크로서비스나 블록체인 노드에서는 한 언어의 호출이 다른 언어의 서버로 넘어갑니다. Option C는 코어 병합 이후 단계에 `CrossLangLinker`를 배치해 언어 경계를 잇습니다:
- **Proto / gRPC**: `.proto` 서비스 정의 ↔ Go 서버 구현체 ↔ TypeScript/Java 클라이언트 스텁 (`serves` / `requests`)
- **Solidity ABI**: `.sol` 컨트랙트 함수/이벤트 ↔ Go(`abigen` 바인딩) 및 TS(`ethers`/`viem`) 호출부 (`binds_to`)
- **CGo / FFI**: Go `import "C"` 주석 및 `C.secp256k1_verify(...)` ↔ C Translation Unit 심볼 (`calls`)

---

## 7. 의존성 기반 증분 빌드 (`incremental == cold` 보장)

### 7.1 왜 기존 CKG 증분 빌드는 실패하고 폐기되었는가?
[pipeline.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/pipeline.go#L216-L218)와 [ACCURACY-ROADMAP.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/ACCURACY-ROADMAP.md#L140-L141)에 기록된 대로, 과거 증분 빌드는:
1. 파일 A를 수정했을 때 A를 `import`/`include`하는 파일 B의 타입 추론이나 Promoted Method, Cross-file 락 전파를 다시 계산하지 못했습니다.
2. `PendingRef`가 이름 기반으로 재해석되면서 `core/types/transaction.go` 수정 시 9,337개의 중복 `uses_type` 엣지와 누락 엣지가 발생해 **13개 편집 테스트 중 11개에서 Cold 빌드와 불일치**했고, 결국 폐기되었습니다.

### 7.2 Option C의 3-Route 의존성 클로저 증분 전략
1. **무변경 (`0 ms`)**: `BuildScope` 파일 해시가 같으면 기존 `active` `view_gen`을 그대로 재사용합니다.
2. **부분 변경 (`< 40%` churn, 목표 `≤ 2.0초`)**:
   - 각 언어가 `Dependencies()` SPI로 보고한 `file_deps` 테이블에서 수정된 파일의 **역방향 의존 클로저(Reverse Closure)**(Go는 영향받는 패키지 단위, C/C++는 해당 헤더를 직·간접 `#include`하는 Translation Unit 집합)를 구합니다.
   - 해당 파일과 역의존 범위만 Tier A + 패키지 스코프 Tier B로 다시 계산해 새 `view_gen`에 Shadow Write하고, Trigram/FTS/Delta-Reach를 갱신한 뒤 Atomic Swap으로 교체합니다.
   - 무거운 전역 패스(VTA, 전역 락 전파)는 비동기 백그라운드 세대(`analysis_generations`)로 분리해 로컬 편집 지연을 막습니다.
3. **대규모 변경 (`≥ 40%` churn 또는 설정/스키마 변경)**: Bulk-Droppable Index를 끄고 전체 Cold 빌드를 실행합니다.
4. **불변 검증 게이트**: CI에서 `go test ./internal/core/verify/...` (`TestCompareCold_IncrementalEqualsCold`)를 돌려 **임의 편집 후 증분 그래프와 새로 만든 Cold 그래프의 차이(diff)가 정확히 0건**인지 기계적으로 검증합니다([04 실행플랜 Wave 3](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/04-execution-roadmap-plan.md#L120-L131)).
