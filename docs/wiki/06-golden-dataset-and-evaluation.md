# 06. Golden Test Dataset과 과학적 평가 프로토콜

> **이 문서의 목표**: 왜 과거 에이전트 평가(2026-11-16~20)가 폐기될 수밖에 없었는지 이해하고, **LLM 평가의 4대 함정 회피 · Compiler Ground Truth Gate · `dev`/`tune`/`holdout` 엄격 분할 · 5축 정량 채점 루브릭 · 4-Arm Ablation · Pareto Frontier** 를 통해 연구의 신뢰성과 재현성을 지키는 방법을 마스터합니다.

---

## 1. 직관적 배경: "측정기가 고장 나면 수술은 실패한다"

[GRAPH-MCP-AGENT-EVAL-2026-11-20.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/GRAPH-MCP-AGENT-EVAL-2026-11-20.md#L3-L15)의 첫머리에는 쓰라린 교훈이 적혀 있습니다:

> *"2026-11-25부터 이 보고서의 결과를 근거로 쓰지 않는다. 이 측정은 schema 1.37 그래프에서 했는데, 그 그래프가 소스와 달랐다. 이어 붙인 호출 지점 3,065개가 하나로 합쳐져 있었고, 함수 안 지역 struct의 field 사용 547곳이 패키지 수준 field로 잘못 연결돼 있었다."*

게다가 같은 바이너리·같은 프롬프트로 돌린 실험끼리도 `core recall`이 **0.15~0.20**씩 요동쳤습니다([GRAPH-MCP-AGENT-EVAL-2026-11-20.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/GRAPH-MCP-AGENT-EVAL-2026-11-20.md#L50-L51)). **그래프 자체가 틀렸는데 LLM 에이전트를 붙여 평가해 봤자 시간과 API 비용만 낭비된다**는 사실을 뼈저리게 확인한 것입니다.

---

## 2. LLM 코드 지능 평가에서 흔한 4대 함정과 해법

| 함정 | 왜 위험한가? | `golden-dataset-v1`의 해결책 |
|---|---|---|
| **1. 그래프 결함 미검출 (Garbage In, Garbage Out)** | 그래프에 엣지 누락/오연결이 있으면, 검색 알고리즘이 아무리 좋아도 오답이 나옴 | **Zero-LLM Compiler Ground Truth Gate (`ckg verify`)**: LLM을 부르기 전 `go/types`, `tsc`, `clangd` 등 컴파일러 참값으로 `missing=0`, `misresolved=0`을 먼저 통과 |
| **2. 사전학습 데이터 오염 (Contamination)** | 공개 유명 오픈소스(예: `go-ethereum`, `grpc-go`)는 LLM이 이미 암기해 검색 도구가 없어도 답을 맞힘 | **완전 자체 제작된 합성 다중언어 픽스처 50건** + 비공개 스냅샷에 `change_requests.committed_at` 시간 차단(Anti-Leakage Cutoff) 적용 |
| **3. 비결정적 LLM-as-a-Judge 노이즈** | LLM 심판이 채점하면 같은 모델도 실행마다 15~20% 변동이 생겨 알고리즘 튜닝 효과를 구별 불가 | **결정론적 기계 채점**(정답 심볼 ID 집합, 필수 엣지 집합, 실존 파일:라인 체크, tiktoken 토큰, Safety 규칙 ID) + 최종 릴리스 3회 반복 분산 보고 |
| **4. Holdout 누수 (Overfitting)** | 실패한 테스트 케이스를 보고 가중치나 프롬프트를 고친 뒤 같은 문제로 다시 합격 판정을 내리는 자기기만 | **`dev`(11) / `tune`(18) / `holdout`(21)** 엄격 분할. `holdout` 실패 원인을 보고 코드를 고쳤다면 즉시 그 케이스를 `tune`으로 강등하고 새 `holdout` 보충 |

---

## 3. Golden Dataset v1 (`golden-dataset-v1.json`, 총 50건) 해부

[03 평가규격](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/03-golden-test-dataset-spec.md)과 머신 리더블 명세 [golden-dataset-v1.json](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/golden-dataset-v1.json)은 총 **50개** 케이스를 3개 트랙으로 구성합니다.

### 3.1 트랙별 구성 (`dev: 11` / `tune: 18` / `holdout: 21`)

- **Track A — Go 1단계 핵심 (25건, 5개 컴파일 가능 마이크로 픽스처)**:
  - `A1` (`eval/golden/fixtures/go/pkg/disambig`, 5건): 동명 패키지 충돌(`bn256/google` vs `cloudflare`), 지역 타입 섀도잉(`core.Genesis`), Promoted Method, Build Tag, 다중 `init()`.
  - `A2` (`eval/golden/fixtures/go/pkg/dispatch`, 5건): **VTA 도달 구현(`LiveBFT`) vs CHA 미끼(`UnusedMockEngine`)**, 등록 맵 콜백, 제네릭 리시버, External 경계, 3-hop.
  - `A3` (`eval/golden/fixtures/go/pkg/concur`, 5건): AB-BA 락 역전, 비보호 필드 Race, 언버퍼드 채널 고루틴 누수, 루프 내 `defer Unlock`, 필드 채널 별칭.
  - `A4` (`eval/golden/fixtures/go/pkg/logic`, 5건): `:=` `err` 섀도잉, 캐시 포인터 별칭 변조, 가드 누락, 조기 return 누수, 불변식 위반.
  - `A5` (`eval/golden/fixtures/go/pkg/secrat`, 5건): SQL/Cmd Taint, 시크릿 로그 누출, 정수 오버플로, 테스트/생성 코드 배제, **의도된 `tipCache` 삭제 금지(Anti-Slop, `GT-GO-25`)**.
- **Track B — 6대 언어 확장 (18건, 언어별 3건)**:
  - **Python** (MRO/데코레이터, `asyncio` 블로킹, SQLi/Pickle) · **TypeScript** (Barrel/alias, unawaited Promise, Prototype Pollution) · **Rust** (Trait/매크로, `.await` 경계 `std::sync::Mutex` 데드락, `unsafe`) · **C** (`#ifdef`/`static`, `goto cleanup` 누수, UAF) · **C++** (오버로드/`virtual`, RAII AB-BA 데드락, Dangling `string_view`) · **Java** (`@Override`/DI, `synchronized`+I/O, 역직렬화/SQLi).
- **Track C — Cross-Language + Vector + Honesty (7건)**:
  - Proto/gRPC(Go↔TS), Solidity↔Go ABI, CGo(Go↔C FFI), 한국어 증상→영어 코드+ADR 제약, 증분==콜드 parity, **부재 API 정직 거절 (`Abstention Gate`, `GT-XL-06`)**.

### 3.2 적대적 노이즈 함정과 `must_not_suggest`
단순히 정답 심볼을 포함하는지(`core_symbols`)만 검사하는 것이 아니라, 각 케이스는 `must_exclude_noise`(예: `cloudflare:PairingCheck`, `UnusedMockEngine`)와 `must_not_suggest`(예: *"tipCache를 무조건 삭제"*)를 명시합니다. 즉 **"정답을 찾고 + 함정을 피하고 + 금지된 Slop을 제안하지 않아야"** 합격합니다.

---

## 4. 5축 정량 채점 루브릭 (Acceptance Gates)

| 평가 축 | 측정 대상 (쉽게 이해하기) | Go 1단계 합격 기준 | 다중언어 최종 기준 |
|---|---|---|---|
| **Axis 1: 그래프 구축 진실성** | 컴파일러/LSP/SCIP 참값 대비 누락·오연결·증분 차이 | `Misresolved=0`, `Missing=0`, `CallRecall≥0.999`, `IncDiff=0` | 정적 언어 `≥0.99`, 동적 언어 `≥0.92`, `IncDiff=0` |
| **Axis 2: Single-Turn Grep 정밀도** | 정답 위치 적중률, 노이즈 배제율, 줄번호 환각 | `ExactR@1≥0.98`, `RegexLine=1.00`, `NoiseExcl≥0.98`, **`Halluc=0`** | 전 언어 `ExactR@1≥0.95`, **`Halluc=0`** |
| **Axis 3: Root-Cause & 논리 탐색** | 1턴 응답 안에 핵심 심볼·필수 엣지·논리 경보 포함률 | `CoreRecall≥0.92`, `EdgeRecall≥0.95`, `LogicF1≥0.85` | 전 트랙 `CoreRecall≥0.88`, `EdgeRecall≥0.90` |
| **Axis 4: Safety·Anti-Slop·정직성** | 동시성/보안 경보, SWE-Shield 제약 준수, 부재 API 거절 | `HazardRecall≥0.90`, `ConstraintAdh≥0.95`, **`Abstention=1.00`** | `HazardRecall≥0.85`, `ConstraintAdh≥0.90`, **`Abstention=1.00`** |
| **Axis 5: 리소스·토큰 Pareto 효율** | `cl100k_base` 토큰, `rg` 대비 비율, p95 지연, DB 크기 | `≤2,500 tok/turn` (`vs rg ≤0.25x`), `p95≤20ms`, `≤60 KB/file` | `≤3,000 tok/turn` (`vs rg ≤0.30x`), 1파일 증분 `≤2s` |

---

## 5. 4-Arm Ablation (인과적 기여도 분리 실험)

왜 `CKS v2` 하나만 테스트하지 않고 4개의 Arm을 나란히 실행할까요? 예를 들어 한국어 증상 쿼리에서 점수가 올랐을 때, 그것이 **Vector 덕분인지, Graph 덕분인지, 아니면 둘의 결합 덕분인지** 증명하기 위해서입니다.

```mermaid
flowchart LR
  DATA["동일한 50개 Golden Case + 동일 예산/하네스"] --> A0["Arm 0: rg + Read (텍스트 검색 기준선)"]
  DATA --> A1["Arm 1: Vector-Only (BGE-M3/MiniLM 의미 검색만)"]
  DATA --> A2["Arm 2: Graph-Only (AST/VTA/HITS/Trigram만)"]
  DATA --> A3["Arm 3: CKS v2 Hybrid (Graph + N:M Vector + Safety + CKX1)"]
```

- **`Arm 0 (rg + Read)`**: `ckg-4way` α 모드처럼 단순 키워드/정규식에서는 매우 강하지만, 동명이인/VTA/3-hop/한국어 증상/제약 조회에서는 무너지며 토큰을 3~50× 더 씁니다.
- **`Arm 1 (Vector-Only)`**: 한국어 증상을 영어 코드로 잇는 데는 강하지만, 정확한 호출 체인(`A -> B -> C`), 락 순서 역전, 줄번호 정확도에서는 취약합니다.
- **`Arm 2 (Graph-Only)`**: 구조·동시성·정밀 위치는 최상이지만, 식별자가 전혀 없는 자연어 증상과 숨은 PR/ADR 의도(`tipCache` 제약)를 못 찾습니다.
- **`Arm 3 (CKS v2 Hybrid)`**: 세 팔의 한계를 상호 보완해 **모든 트랙에서 최고 정확도와 최저 토큰을 동시에 달성함**을 입증합니다.

---

## 6. Pareto Frontier (정확도 vs 토큰 효율) 읽는 법

LLM 시스템에는 공짜 점심이 없습니다. 무조건 컨텍스트를 3만 토큰씩 퍼부으면 정확도가 조금 오를 수 있지만, 지연시간·비용·*Lost-in-the-Middle* 이 폭증합니다. 반대로 토큰을 너무 자르면(β 모드 0% 정답) 무용지물이 됩니다.

```text
정확도 / Core Recall (%)
100% |                                       * Arm 3 (CKS v2: ~1.8k tok, 93%+)
     |                                       ^-- Pareto Optimal (적은 토큰 + 최고 정확도)
 90% |                                              o Arm 0 (rg+full: ~15k tok, 90%)
     |                                                (Dominated: CKS v2보다 토큰은 8배 쓰고 정확도는 낮음)
 80% |                     x CKG old-delta (~3.5k tok, 83%, 환각 10건)
     |
 65% |                 . Arm 1 (Vector) / CKG old-gamma (~4.0k tok, 67%)
     |
  0% +-------------------------------------------------------------------------->
     0          2k          4k          8k          15k         30k   평균 소비 토큰 / 턴
```

- **지배당함 (Dominated)**: 오른쪽 아래에 놓인 점(예: `rg+full` 15k tok / 90%, `old-delta` 3.5k tok / 83%)은 **왼쪽 위에 있는 `Arm 3 (CKS v2)`** 에 의해 정확도와 토큰 양쪽 모두에서 완전히 열세입니다.
- **Pareto Frontier (최적 경계선)**: 좌상단(적은 토큰 + 높은 정확도)을 향해 밀어 올린 경계선. Option C의 궁극적 목표는 `ContentText` + `CKX1` + `AST Salience Elision` + `Query-Seeded PPR` + `11대 정적 규칙` + `N:M Anti-Slop`의 결합으로 **기존 모든 방식의 좌상단 Pareto Frontier를 개척**하는 것입니다.

---

## 7. 지속적 회귀 실행 명령어 (표준 연구 워크플로우)

```sh
# 1. 컴파일러 진실성 및 증분==콜드 게이트 (LLM 비용 0원, 매 PR CI 필수)
go test -count=1 ./internal/core/verify/...

# 2. dev + tune 분할 4-Arm 자동 채점 (<30초, 알고리즘/와이어 튜닝 루프)
cks eval golden \
  --dataset eval/golden/golden-dataset-v1.json \
  --fixtures eval/golden/fixtures \
  --splits dev,tune

# 3. 봉인 holdout 21건 최종 검증 (마일스톤 릴리스 시 3회 반복)
cks eval golden \
  --dataset eval/golden/golden-dataset-v1.json \
  --fixtures eval/golden/fixtures \
  --splits holdout \
  --repeats 3
```
