# CKS v2 기술 위키: 개념 원리부터 Option C 아키텍처까지

> **이 위키의 목적**: `knowledge-system`(CKG/CKV/CKS)을 **저리소스·다중언어·Single-Turn 고정확도 코드 지능 플랫폼(CKS v2, Option C)** 으로 고도화하는 과정에서 등장하는 데이터베이스, 검색/그래프 이론, 컴파일러/정적 분석, LLM-UX, 정량 평가 기법을 **기초 직관부터 수식·실제 코드·선행 설계서까지** 단계별로 완전히 이해할 수 있도록 정리한 한글 기술 문서입니다.

> **구현 상태**: `feat/cks-v2-option-c` 브랜치 기준 **CKS v2 (Option C) Wave 0~4 구현 및 50건 4-Arm × 3회 반복 실측 평가 완료** — [07-implemented-codebase-walkthrough.md](./07-implemented-codebase-walkthrough.md)에서 실제 Go 코드와 벤치마크를 바로 추적할 수 있습니다.

---

## 1. 한눈에 보는 추천 학습 순서

처음 접하는 개발자라면 아래 **1 → 7번 순서**대로 읽는 것을 권장합니다. 각 문서는 **"왜 필요한가(직관) → 기존 방식의 한계(실측) → 동작 원리(예제·다이어그램) → CKS v2 적용 설계 및 실제 구현 코드"** 순서로 구성되어 있습니다.

```mermaid
flowchart LR
  D0["00. 인덱스 및 용어 사전"] --> D1["01. 선행 산출물 4종 가이드"]
  D1 --> D2["02. 저장소와 SQLite v2"]
  D1 --> D3["03. 그래프 랭킹과 하이브리드 검색"]
  D2 --> D4["04. 컴파일러 SPI와 다중 언어"]
  D3 --> D5["05. Safety, Liveness, Anti-Slop과 LLM UX"]
  D4 --> D5
  D5 --> D6["06. Golden Dataset과 4-Arm 평가"]
  D6 --> D7["07. 구현 코드 워크스루와 실측 벤치마크"]
```

---

## 2. 문서별 핵심 가이드

| 순서 | 문서 | 핵심 질문 (이 문서를 읽고 나면 답할 수 있는 것) | 선행 산출물 연결 |
|---:|---|---|---|
| 0 | [00-index.md](./00-index.md) | 전체 위키 지도와 낯선 전문 용어(SSA, VTA, HITS, PPR, ALT A*, `WITHOUT ROWID` 등)의 직관적 뜻은 무엇인가? | 전체 |
| 1 | [01-prior-deliverables-guide.md](./01-prior-deliverables-guide.md) | 왜 `knowledge-system`과 `gortex`를 대조했고, `graph.db`에서 어떤 8가지 병목을 찾았으며, 왜 **안 C(Wave 0~4)** 를 택했는가? | [01 대조분석](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md), [04 실행플랜](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/04-execution-roadmap-plan.md) |
| 2 | [02-storage-and-sqlite-v2.md](./02-storage-and-sqlite-v2.md) | 왜 같은 500개 파일인데 DB가 97.4MB에서 ~18MB로 줄고, `impact` 쿼리가 1ms 미만으로 빨라지는가? | [01 대조분석 §3](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md), [02 설계서 §5](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md) |
| 3 | [03-graph-ranking-and-retrieval.md](./03-graph-ranking-and-retrieval.md) | Trigram 인덱스가 어떻게 정규식 검색을 `<20ms`에 처리하며, HITS·PPR·ALT A*가 왜 기존 PageRank보다 Root Cause를 잘 찾는가? | [01 대조분석 §4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md), [02 설계서 §4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md) |
| 4 | [04-compiler-spi-and-multilang.md](./04-compiler-spi-and-multilang.md) | Hexagonal SPI와 Universal SymbolID v2, CHA vs SSA/VTA, SCIP Bridge가 어떻게 7개 언어 정밀 분석과 `<2s` 증분 빌드를 가능케 하는가? | [02 설계서 §2~3, §6](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md) |
| 5 | [05-safety-liveness-antislop-and-llm-ux.md](./05-safety-liveness-antislop-and-llm-ux.md) | 11대 정적 규칙(CFG/Reaching Defs), pr-77 Slop 버그를 막는 양방향 N:M 조인, CKX1/Elision/Line-Anchor가 왜 토큰 70%↓·환각 0건을 달성하는가? | [01 대조분석 §4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md), [02 설계서 §4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md) |
| 6 | [06-golden-dataset-and-evaluation.md](./06-golden-dataset-and-evaluation.md) | LLM 평가의 4대 함정을 어떻게 피하고, `golden-dataset-v1`(50건)·5축 루브릭·4-Arm Ablation·Pareto Frontier로 성능을 과학적으로 입증하는가? | [03 평가규격](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/03-golden-test-dataset-spec.md), [golden-dataset-v1.json](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/golden-dataset-v1.json) |
| 7 | [07-implemented-codebase-walkthrough.md](./07-implemented-codebase-walkthrough.md) | **`feat/cks-v2-option-c` 구현 완료**: Wave 0~4 설계가 실제 어떤 Go 패키지·함수·SQLite v2 테이블로 구현되었고, Wave 0→4D 실측 벤치마크는 어떠한가? | [05 구현 체크리스트](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/05-master-implementation-checklist.md), [final-release-eval-v2.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/final-release-eval-v2.json) |

---

## 3. 핵심 용어 사전 (Glossary)

각 문서에서 다루는 핵심 기술 용어를 **한 줄 직관**으로 먼저 익혀두면 본문 이해 속도가 크게 올라갑니다.

### 3.1 데이터베이스 & 저장소 (DB & Storage)

| 용어 | 직관적 의미 (한 줄 요약) | 자세히 보기 |
|---|---|---|
| **B-Tree** | 디스크 페이지(보통 4KB) 단위로 정렬된 키를 저장하는 다진 균형 탐색 트리. SQLite의 모든 테이블과 인덱스의 물리 자료구조. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **RowID vs `WITHOUT ROWID`** | 일반 테이블은 숨겨진 64비트 정수 `rowid` B-Tree를 따로 두고 PK 인덱스를 별도 B-Tree로 관리해 조회가 2번 일어난다. `WITHOUT ROWID`는 PK 기준으로 데이터 자체를 클러스터링해 1번 조회로 끝낸다. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **정수 대리키 (`sym_pk`)** | 긴 문자열 ID(`go:github.com/...`) 대신 8바이트 정수 번호표를 붙여 `edges`와 인덱스의 크기와 비교 비용을 대폭 줄이는 키. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **복합 커버링 인덱스** | `WHERE` 필터 컬럼뿐 아니라 `SELECT`에 필요한 컬럼까지 인덱스에 함께 넣어, 원본 테이블을 다시 읽지 않고(Zero Table Lookup) 인덱스만으로 답을 내는 구조. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **WAL & `synchronous=NORMAL`** | 변경 내역을 별도 `-wal` 파일에 순차 기록(Write-Ahead Log)하여 읽기와 쓰기가 서로를 막지 않게 하고, 매 커밋마다 디스크 물리 동기화(`fsync`)를 생략해 쓰기를 가속하는 모드. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **`mmap_size` / `cache_size`** | DB 파일을 OS 가상 메모리에 직접 매핑(Zero-Copy 읽기)하거나 SQLite 프로세스 내 페이지 캐시 크기를 넉넉히 늘려 디스크 I/O를 줄이는 `PRAGMA`. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **Delta-Varint 인코딩** | 오름차순 숫자 목록(`[100, 125, 160]`)을 앞 값과의 차이(`[100, 25, 35]`)로 바꾼 뒤 작은 숫자는 1~2바이트만 쓰는 가변 길이 정수로 압축하는 기법. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **3NF (제3정규형)** | PR 제목·요약처럼 반복되는 속성을 별도 테이블(`change_requests`)로 분리해 중복 저장과 갱신 이상을 없애는 관계형 설계 원칙. | [02 문서](./02-storage-and-sqlite-v2.md) |
| **Shadow Generation & Atomic Swap** | 새 버전을 `view_gen = N+1`로 몰래 다 만든 뒤 포인터/상태 플래그(`active`)만 한 번에 갈아끼워, 읽는 쪽이 반쯤 만들어진 깨진 데이터를 절대 보지 않게 하는 기법. | [02 문서](./02-storage-and-sqlite-v2.md) |

### 3.2 검색 & 그래프 알고리즘 (Search & Graph)

| 용어 | 직관적 의미 (한 줄 요약) | 자세히 보기 |
|---|---|---|
| **Trigram Inverted Index** | 문서의 모든 연속 3글자 조각(`"Pro"`, `"rom"`, `"omo"`)별로 "어떤 파일에 들어있는지" 목록을 미리 만들어, 정규식 검색 전에 후보 파일을 1~5%로 걸러내는 인덱스. | [03 문서](./03-graph-ranking-and-retrieval.md) |
| **Roaring Bitmap** | 수만 개의 정수 ID 집합(Posting List)을 구간 특성에 따라 비트맵·배열·런길이로 섞어 압축하고 초고속 교집합(`AND`) 연산을 수행하는 자료구조. | [03 문서](./03-graph-ranking-and-retrieval.md) |
| **FTS5 & BM25** | SQLite 내장 전문(Full-Text) 검색 엔진(FTS5)과 단어 빈도·희귀도·문서 길이를 고려해 관련성 점수를 매기는 표준 랭킹 공식(BM25). | [03 문서](./03-graph-ranking-and-retrieval.md) |
| **PageRank vs HITS** | PageRank는 들어오는 링크 수로 전역 인기도를 매겨 로거 같은 유틸리티가 과대평가되기 쉽다. HITS는 권위(Authority)와 허브(Hub)를 분리해 범용 허브를 감점할 수 있다. | [03 문서](./03-graph-ranking-and-retrieval.md) |
| **Query-Seeded PPR** | 그래프 전체가 아니라 질의에서 찾은 상위 K개 시드 노드에서만 출발해 2~3단계 랜덤워크를 돌려, 현재 질문과 맥락이 맞는 주변 코드를 찾아내는 기법. | [03 문서](./03-graph-ranking-and-retrieval.md) |
| **ALT (A*, Landmarks, Triangle Inequality)** | 그래프의 소수 거점(Landmark)까지의 거리를 미리 재두고, 삼각부등식으로 목표까지 남은 최소 거리를 추정해 불필요한 탐색을 건너뛰는 최단 경로 가속 기법. | [03 문서](./03-graph-ranking-and-retrieval.md) |
| **RRF vs Continuous-$\alpha$ Fusion** | RRF는 순위 역수만 합산해 점수 차이를 버리지만, Continuous-$\alpha$는 정규화된 키워드·벡터 점수를 질의 성격에 맞는 연속 비율 $\alpha$로 섞어 정밀도를 높인다. | [03 문서](./03-graph-ranking-and-retrieval.md) |

### 3.3 컴파일러 & 정적 분석 (Compiler & Static Analysis)

| 용어 | 직관적 의미 (한 줄 요약) | 자세히 보기 |
|---|---|---|
| **CST vs AST** | CST(Tree-sitter)는 공백·주석·전처리기 토큰 위치까지 원문 그대로 보존하는 구문 트리이고, AST는 문법 핵심만 추린 추상 구문 트리다. | [04 문서](./04-compiler-spi-and-multilang.md) |
| **CHA vs SSA/VTA** | CHA는 인터페이스 메서드를 구현한 모든 타입을 무조건 연결해 오탐(미사용 Mock 등)이 많다. SSA/VTA는 실제 값의 생성·대입 흐름을 따라가 도달 가능한 구현체만 추린다. | [04 문서](./04-compiler-spi-and-multilang.md) |
| **CFG & Reaching Definitions** | CFG는 함수 안의 분기·반복 실행 흐름 그래프이고, Reaching Definitions는 "특정 줄에서 변수에 들어온 값이 덮어쓰기 당하지 않고 어느 줄까지 살아남아 도달하는지" 계산하는 분석이다. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |
| **Postdominator (후방 지배자)** | 함수의 정상 종료 지점으로 가려면 반드시 지나야 하는 노드 관계. 이를 통해 "이 `if` 분기가 저 문장의 실행 여부를 지배하는가(Control Dependence)"를 계산한다. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |
| **Hexagonal Architecture & SPI** | 코어 엔진이 Go/Python/Rust 같은 구체 언어 패키지에 의존하지 않고, 추상 인터페이스(SPI)만 정의하고 언어별 어댑터가 끼워지는(플러그인) 구조. | [04 문서](./04-compiler-spi-and-multilang.md) |
| **SCIP & LSP** | LSP는 에디터용 실시간 언어 서버 프로토콜이고, SCIP는 Sourcegraph가 만든 언어 독립적 오프라인 코드 색인 Protobuf 포맷이다. | [04 문서](./04-compiler-spi-and-multilang.md) |
| **Safety vs Liveness** | Safety는 "나쁜 상태(레이스, 오버플로, 오염)가 절대 안 생김", Liveness는 "기다리던 일(락 해제, 채널 수신, 루프 종료)이 결국 진행됨(데드락/누수 없음)"을 뜻한다. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |

### 3.4 LLM-UX & 평가 (LLM-UX & Evaluation)

| 용어 | 직관적 의미 (한 줄 요약) | 자세히 보기 |
|---|---|---|
| **Slop Code & Anti-Slop** | LLM이 프로젝트의 숨은 설계 의도(PR/ADR/불변식)를 모른 채 그럴듯하지만 위험한 패치(예: 의도된 캐시 삭제)를 내놓는 현상(Slop)과 이를 구조적으로 막는 기법. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |
| **AST Salience Elision** | 핵심 함수는 원문 전체를 보여주고, 주변 호출자/피호출자 함수는 시그니처와 중요 분기(락/에러/쓰기)만 남긴 채 본문을 `{ /* N lines elided */ }`로 접어 토큰을 아끼는 압축 기법. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |
| **Line-Anchored Body** | 코드 본문 각 줄 앞에 `812| `처럼 실제 줄번호를 직접 붙여 LLM이 줄번호를 어림짐작하다 환각을 일으키지 못하게 만드는 기법. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |
| **Lost-in-the-Middle** | LLM이 긴 프롬프트의 맨 앞(Primacy)과 맨 뒤(Recency)는 잘 기억하지만 중간 내용은 쉽게 놓치는 주의력 편향 현상. | [05 문서](./05-safety-liveness-antislop-and-llm-ux.md) |
| **Ablation (제거/분리 실험)** | 전체 시스템에서 특정 요소(`rg`, Vector, Graph, Hybrid)를 하나씩 떼거나 붙여가며 각 구성요소가 성능에 기여한 순수 몫을 측정하는 실험법. | [06 문서](./06-golden-dataset-and-evaluation.md) |
| **Pareto Frontier** | 정확도를 높이면서 토큰을 줄이는 두 목표 사이에서, 다른 어떤 대안보다 한쪽을 희생하지 않고서는 더 개선할 수 없는 최적 균형선. | [06 문서](./06-golden-dataset-and-evaluation.md) |

---

## 4. 코드베이스 및 산출물 빠른 참조

- **선행 산출물 4종**:
  - [01-comparative-analysis-cks-vs-gortex.md](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md)
  - [02-refactoring-architecture-and-schema.md](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md)
  - [03-golden-test-dataset-spec.md](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/03-golden-test-dataset-spec.md) (+ [golden-dataset-v1.json](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/golden-dataset-v1.json))
  - [04-execution-roadmap-plan.md](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/04-execution-roadmap-plan.md)
- **CKS v2 (Option C 구현 완료 — `feat/cks-v2-option-c`) 핵심 진입점**:
  - Hexagonal Core & 오케스트레이터: [frontend.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/spi/frontend.go), [orchestrator.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/merge/orchestrator.go), [verify.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/core/verify/verify.go)
  - SQLite v2 & Vector Bridge: [schema_v2.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/schema_v2.sql), [store.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/sqlite/store.go), [bridge.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/storage/vector/bridge.go)
  - Single-Turn 검색 · CKX1 · 7-Tool Facade: [router.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/router/router.go), [composer.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/retrieval/composer/composer.go), [ckx1.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/mcp/wire/ckx1.go), [facade.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/mcp/facade/facade.go)
  - CLI & 실측 평가 결과: [golden.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/cmd/cks/evalcli/golden.go), [mcp.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/cmd/graph/mcp.go), [final-release-eval-v2.json](file:///Users/wm-it-25_0220/Work/github/knowledge-system/eval/golden/final-release-eval-v2.json)
- **현행 코드베이스(`knowledge-system` As-Is 핵심 파일)**:
  - 저장소 스키마/리더: [schema.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/schema.sql), [sqlite.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/sqlite.go), [sqlite_reader.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/sqlite_reader.go)
  - 빌드/언어 파이프라인: [pipeline.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/pipeline.go), [language_runners.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/language_runners.go), [dispatch.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/parse/golang/dispatch.go)
  - 계약/점수/MCP: [contract.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/contract/contract.go), [score.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/score/score.go), [content.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/content.go), [search_code.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/search_code.go)
  - 선행 연구/평가 기록: [ACCURACY-ROADMAP.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/ACCURACY-ROADMAP.md), [DIRECTION-REVIEW-2026-11-13.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/DIRECTION-REVIEW-2026-11-13.md), [ckg-4way Report](file:///Users/wm-it-25_0220/Work/github/knowledge-system/system/eval/ckg-4way/Report.md)
