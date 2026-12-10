# 01. 선행 산출물 4종 완전 가이드: 왜 Option C인가?

> **근거 산출물**: [01 대조 분석](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md) · [02 리팩토링 설계서](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md) · [03 Golden 평가 규격](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/03-golden-test-dataset-spec.md) · [04 실행 플랜](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/04-execution-roadmap-plan.md)

---

## 1. 직관적 배경: 두 개의 거울이 만난 이유

AI 코딩 에이전트가 복잡한 저장소를 수정할 때 가장 자주 실패하는 두 가지 지점이 있습니다.

1. **의미 정확도 실패**: 인터페이스 뒤에 숨은 실제 구현체를 못 찾거나, 락 순서 역전/고루틴 누수 같은 동시성 함정을 놓치거나, 프로젝트의 숨은 설계 의도(예: "이 캐시는 의도적으로 유지한다")를 모르고 코드를 망가뜨리는 경우.
2. **엔지니어링·토큰 실패**: 인덱스를 만드는 데 1분 가까이 걸리고, DB가 수백 MB로 부풀어 오르고, 한 번 질문할 때마다 2~3만 토큰을 쏟아내어 LLM이 핵심을 놓치거나 비용 한도에 걸리는 경우.

흥미롭게도 선행 연구는 서로 **정반대의 강점**을 가진 두 코드 지식 시스템을 마주 세워 분석하는 데서 출발했습니다.

- **`knowledge-system` (CKG / CKV / CKS)**: **컴파일러·정적 분석(Compiler-First Truth)** 에 극단적으로 충실합니다. Go 컴파일러(`go/packages`, `go/types`, `SSA`, `VTA`)로 99.96%+ 정확도의 호출·인터페이스·채널·락 그래프를 만들고, 컴파일러/추적 기반 검증(v1 ckg verify / observe)으로 그래프 결함까지 0으로 검증합니다.
- **`gortex`**: **시스템 엔지니어링·확장성·토큰 경제성(Scale & Agent-UX First)** 에 극단적으로 충실합니다. 257개 언어를 초고속으로 인덱싱하고, SQLite 물리 계층 튜닝·사전계산 도달성(`0.76ms`)·GCX1 탭 구분 와이어 포맷(`−27.4%` 토큰)·AST 바디 생략(`elide`)으로 서브밀리초 응답과 최소 토큰을 달성했습니다.

| 비교 축 | `knowledge-system` (CKG `1.47`) | `gortex` | 결합 시 시너지 (CKS v2) |
|---|---|---|---|
| **핵심 철학** | 컴파일러 진실성 & 깊은 실행 의미론 | 시스템 스케일 & Agent 토큰 경제성 | **정밀한 의미를 최소 토큰·최소 지연으로 전달** |
| **Go 정적/동적 정밀도** | 정적 호출 `0.9996`, 인터페이스 실행 recall `693/693 (100%)` | AST 85~95%, LSP 보강 시 99%+ | CKG의 Go SSA/VTA/동시성 자산 유지 |
| **DB 크기 (~450~500 Go 파일)** | **97.4 MB** (`43,389` 노드, 76.8% Statement) | **~15 MB** (`5,583` 노드, 선언 중심) | Statement 분리 + zstd Blob으로 **−75~80%** |
| **로컬 1파일 수정 재색인** | **40~60초** (증분 빌드 폐기, Cold 전용) | **0.15~0.5초** (3-Route Warm Reconcile) | 의존성 스코프 증분 복원으로 **≤ 2초** |
| **MCP 응답 형식 & 토큰** | `ContentBoth` (JSON 2중 전송), 최대 95~305 KB | `GCX1` 탭 포맷 + AST `elide` (`150~2,000 tok`) | `ContentText` + `CKX1` + Line-Anchor로 **−65~75%** |
| **다중 언어 확장성** | 4개 언어 (비-Go는 이름 기반 매칭 중심) | 257개 언어 (Tree-sitter + LSP/SCIP) | Hexagonal SPI + SCIP Bridge로 7대 주력 언어 통합 |

---

## 2. 실측 `dbstat`이 폭로한 As-Is 8대 병목

막연한 추측이 아니라, 과거 v1 평가 빌드(make -C graph eval)로 빌드한 자가 색인 `graph.db` (509개 Go 파일, Schema 1.24 기준 `97.4 MB` / `24,935` 페이지)를 `sqlite3` `dbstat`으로 직접 해부하고 에이전트 평가 로그를 교차 분석한 결과, 다음 **8대 병목**이 드러났습니다.

```text
graph.db 실측 해부 (509 Go 파일 = 97.4 MB, go-stablenet ~990 파일 = 308 MB)
├── edges + 3 indexes         29.84 MB (30.6%)  <- 172,326행 중 changed_in 63.8%, contains 19.6%
├── nodes + 6 indexes         24.04 MB (24.7%)  <- 43,389행 중 Statement 노드 76.8%!
├── node_prs                  13.69 MB (14.1%)  <- PR 제목/요약을 노드마다 복제 (비정규화)
├── blobs + index              9.07 MB  (9.3%)  <- 42,709행 (파일당 평균 84개 중첩 슬라이스 중복)
├── pending_refs + 2 indexes   6.72 MB  (6.9%)  <- 증분 빌드 폐기 후 미사용 잔재
├── nodes_fts                  4.59 MB  (4.7%)  <- 검색 제외 대상 Statement/Commit/Hunk까지 색인
├── pkg_tree + 2 indexes       4.55 MB  (4.7%)  <- Statement 노드까지 트리에 포함(40,396행)
└── topic_tree + 기타          4.90 MB  (5.0%)
```

이 수치와 [content.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/content.go#L33), [search_code.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/search_code.go#L262-L330), [score.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/score/score.go#L88-L171), [pipeline.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/pipeline.go#L216-L253) 코드를 대조해 정리한 **8대 근본 병목**은 다음과 같습니다.

1. **76.8% Statement 노드 폭증**: `CallSite`, `IfStmt`, `LoopStmt`, `ReturnStmt`, `SwitchStmt` 등을 전부 독립 `nodes` 행으로 저장([enums.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/types/enums.go#L45-L49))해 노드·인덱스·FTS가 5~8배 비대해졌습니다.
2. **84× Blob 중복 저장**: 파일 1개의 소스 안에 함수 1개와 문장 30개가 중첩되어 있는데, 각각의 텍스트 조각을 `blobs`에 따로 복제 저장해 파일당 평균 84개 행이 쌓였습니다.
3. **비정규화 `node_prs` (13.69 MB)**: PR 1개가 500개 심볼을 고치면 동일한 PR 제목/요약 문자열이 500행에 그대로 복제되었습니다([schema.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/schema.sql#L132-L143)).
4. **SQLite 물리 계층 & N+1 쿼리 병목**: `edges`에 `(src, type)` 복합 커버링 인덱스가 없고([schema.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/schema.sql#L80-L82)), `OpenReadOnly()`에 `mmap_size`/`cache_size`/`temp_store=MEMORY`가 없으며([sqlite.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/sqlite.go#L72-L84)), `search_code`는 첫 호출 시 파일마다 `NodesByFilePath`+`BlobsByFilePath` N+1 SQL을 실행해 초기 로딩에 **3~29초**가 걸렸습니다.
5. **평탄한 PageRank 붕괴**: [score.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/score/score.go#L88-L171)의 전역 PageRank는 함수의 **85%가 최솟값 1.5배 이내**에 몰려 **465개 동점 묶음**을 만들었고, 이 때문에 정답 함수가 89위·118위로 밀렸습니다.
6. **`ContentBoth` 2× 와이어 직렬화 & 무압축 응답**: [content.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/content.go#L33)의 `DefaultContentMode = ContentBoth`가 `text`와 `structuredContent`에 같은 JSON을 두 번 담아 보내고, `search_code`는 최대 94~305 KB를 그대로 전송해 LLM의 *Lost-in-the-Middle* 과 비용 폭증을 일으켰습니다.
7. **단방향 Vector 조인과 `pr-77` Slop 버그**: `ckv` 청크가 `canonical_id` 1개만 단방향으로 들고 있어([ACCURACY-ROADMAP.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/ACCURACY-ROADMAP.md#L79-L82)), 그래프가 찾은 심볼의 PR 의도나 도메인 제약(#132: "트랜잭션별 tip 캐시는 의도적으로 유지")을 역조회하지 못해 LLM이 의도된 캐시를 지워버리는 *slop code* 를 제안했습니다([DIRECTION-REVIEW-2026-11-13.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/DIRECTION-REVIEW-2026-11-13.md#L33-L36)).
8. **Cold 전용 44초 빌드 & 다중언어 비대칭**: 과거 증분 빌드가 Cold와 11/13 편집에서 불일치해 폐기되면서([pipeline.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/buildpipe/pipeline.go#L216-L218)) 매번 40~60초 Cold 빌드를 돌려야 했고, Go 외 언어(TS/Sol/Proto)는 이름 기반 매칭에 머물러 있었습니다.

---

## 3. 선행 산출물 4종의 구조와 연결고리

이 8대 병목을 풀기 위해 작성된 선행 산출물 4종은 **진단 → 설계 → 평가 → 실행**의 완결된 고리를 이룹니다.

```mermaid
flowchart TB
  S1["01. 대조 분석 보고서: As-Is 8대 병목 진단과 8대 해결 방안 도출"] --> S2["02. 리팩토링 설계서: Hexagonal SPI + SQLite v2 DDL + CKX1 포맷"]
  S1 --> S3["03. Golden 평가 규격: 50개 다중언어 케이스 + 5축 루브릭 + 4-Arm Ablation"]
  S2 --> S4["04. 실행 플랜: 안 A/B/C 전략 비교 및 Wave 0~4 마스터 로드맵"]
  S3 --> S4
```

- **01 대조 분석**: "무엇이 왜 느리고 부정확한가?"를 `dbstat`과 `gortex` 비교 데이터로 증명하고, 8대 해결 방안을 제시합니다.
- **02 리팩토링 설계서**: 8대 해결 방안을 실제 Go 패키지 경계(`internal/core/spi`, `internal/frontends/*`, `internal/storage/sqlite`, `internal/retrieval/*`, `internal/mcp/*`), 7개 언어 EBNF `SymbolID`, 13개 테이블의 SQLite v2 DDL, CKX1 응답 예시로 구체화합니다.
- **03 Golden 평가 규격**: 개선이 진짜인지 허상인지 판정하기 위한 50개 테스트 케이스([golden-dataset-v1.json](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/golden-dataset-v1.json))와 `dev`(11) / `tune`(18) / `holdout`(21) 분할 규칙, 5축 게이트를 정의합니다.
- **04 실행 플랜**: 위 설계를 어떤 순서로 안전하고 빠르게 구현할지 전략 대안(안 A/B/C)을 평가하고 Wave 0~4 실행 로드맵을 확정합니다.

---

## 4. 왜 안 A·안 B를 버리고 "안 C"를 선택했는가?

큰 시스템을 개편할 때 엔지니어링 팀이 빠지기 쉬운 두 가지 함정이 **안 A(Big-Bang 전면 재작성)** 와 **안 B(임시방편 미세 패치)** 입니다.

| 전략 대안 | 핵심 방식 | 왜 실패하거나 비효율적인가? | 판정 |
|---|---|---|---|
| **안 A: Big-Bang 전면 재작성** | SQLite v2 + 7언어 SPI + MCP를 처음부터 한 번에 새로 작성한 뒤 마지막에 테스트 | 8~12주 동안 검증 가능한 결과물이 없고, 기존 Go 컴파일러/동시성 자산(Schema 1.47)과 충돌하거나 Schema 1.37 같은 숨은 데이터 결함이 누적됨 | 비추천 |
| **안 B: 현행 구조 미세 패치** | `schema.sql`·`buildpipe`를 그대로 두고 쿼리·프롬프트만 튜닝 | Statement 76.8% 폭증, Blob 84× 중복, Cold 44초, 단방향 Vector 조인이라는 구조적 천장 때문에 근본 돌파가 불가능 | 비추천 |
| **안 C: Baseline-First Strangler + ROI-Ordered Vertical Waves** | 기준선(Wave 0) 먼저 고정 → 무중단 Quick-Win(Wave 1) → SQLite v2 & Go 1단계(Wave 2) → 증분 & SPI 분리(Wave 3) → SCIP/LSP 다중언어(Wave 4) | 기존 `store.Reader` 인터페이스를 유지한 **Strangler Fig 패턴**(낡은 나무 줄기를 감싸며 새 줄기가 자라나 점진적으로 교체하는 방식)으로 위험을 최소화하고 1~2주 만에 체감 성능 도약 | **최종 선택** |

### 안 C의 3대 핵심 레버 (왜 속도와 정확도를 동시에 잡는가?)

1. **측정 지반 선행 (Wave 0 — "눈을 뜨고 수술하기")**: 과거 11월 16~20일 실험이 시행착오에 빠졌던 원인(비결정적 LLM 채점, 그래프 버그 미검출, `tune`/`holdout` 혼용)을 **LLM 비용 0원·10초 결정론적 하네스**로 먼저 고정합니다. 기준선이 있으면 이후 모든 Wave의 효과가 즉시 숫자로 증명됩니다.
2. **80/20 병목 선제 타격 (Wave 1)**: 테이블 스키마를 뒤엎기 전에도 `ContentBoth` → `ContentText`, CKX1 + AST Elision, SQLite 커버링 인덱스 + PRAGMA, Trigram 프리필터, HITS + PPR 5가지만으로 **토큰 −60% 이상·쿼리 지연 −80%** 를 첫 주 안에 확보합니다.
3. **SCIP Bridge 레버리지 (Wave 4)**: 6개 언어(Python, TS, Rust, C, C++, Java)의 타입·호출 해석기를 각각 만들면 수개월이 걸리지만, **공통 Tree-sitter(Tier A) + 단일 SCIP Protobuf Importer(`scipbridge`) + Lazy LSP Router(`lspbridge`)** 를 구축하면 한 번의 핵심 투자로 6개 언어를 단기간에 돌파합니다.

### Wave 0 ~ Wave 4 실행 임계 경로

```mermaid
flowchart LR
  W0["Wave 0: Golden 기준선 및 Go 25건 픽스처 (3-5일)"]
  W1A["Wave 1A: ContentText + CKX1 + AST Elision (3일)"]
  W1B["Wave 1B: 커버링 인덱스 + Trigram + HITS/PPR (4일)"]
  W2A["Wave 2A: SQLite v2 File-Blob + StmtFacts + 3NF (5일)"]
  W2B["Wave 2B: Reach/ALT + 11대 Safety 규칙 + N:M 조인 (5일)"]
  W2C["Wave 2C: 7-Tool Facade + Go 1단계 게이트 (3일)"]
  W3["Wave 3: file_deps 증분 빌드 + Core SPI 분리 (5-7일)"]
  W4A["Wave 4A: SCIP/LSP 브리지 + TS/Python (5일)"]
  W4B["Wave 4B: Rust/Java 프런트엔드 (5일)"]
  W4C["Wave 4C: C/C++ PreParser + Cross-Lang Linker (5일)"]
  W4D["Wave 4D: 봉인 Holdout 21건 4-Arm 최종 검증 (3일)"]

  W0 --> W1A
  W0 --> W1B
  W1A --> W2C
  W1B --> W2A
  W2A --> W2B
  W2B --> W2C
  W2C --> W3
  W3 --> W4A
  W4A --> W4B
  W4A --> W4C
  W4B --> W4D
  W4C --> W4D
```

---

## 5. 다음 읽을거리

- DB 크기를 80% 줄이고 조회 지연을 서브밀리초로 낮추는 물리 원리가 궁금하다면: [02. 저장소와 SQLite v2](./02-storage-and-sqlite-v2.md)
- PageRank의 한계와 Root-Cause 그래프 탐색 알고리즘이 궁금하다면: [03. 그래프 랭킹과 하이브리드 검색](./03-graph-ranking-and-retrieval.md)
