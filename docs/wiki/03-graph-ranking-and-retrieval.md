# 03. 그래프 랭킹, 고속 탐색 및 하이브리드 검색

> **이 문서의 목표**: 왜 기존 `search_code`의 콜드 스타트가 3~29초 걸렸고 PageRank에서는 정답 함수가 89위로 밀렸는지 이해하고, **Trigram 역인덱스 · 선언 전용 FTS5 · Provenance-Weighted HITS · Query-Seeded PPR · Depth-3 Reach · ALT A* · Continuous-$\alpha$ Fusion** 의 수학적·알고리즘적 원리를 마스터합니다.

---

## 1. 직관적 배경: 두 가지 검색 실패

코드베이스에서 버그의 근본 원인을 찾는 과정은 **① 단서 찾기(Seed Recall)** 와 **② 인과관계 따라가기(Graph Ranking & Traversal)** 두 단계로 나뉩니다. 현행 `knowledge-system`은 두 단계 모두에서 치명적인 병목이 있었습니다.

1. **단서 찾기 병목**: 정규식 검색(`search_code`)은 정확하지만, 첫 호출 때 DB의 모든 파일과 블롭을 N+1 SQL로 메모리에 전부 올린 뒤 처음부터 끝까지 정규식을 돌려 **3~29초**가 걸렸습니다([search_code.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/search_code.go#L262-L330)).
2. **인기 편향과 맥락 부재**: `score.go`의 전역 PageRank는 *"질문이 무엇이든"* 그래프 전체의 링크 수만 세었기 때문에, 모든 함수가 호출하는 로거/에러 래퍼만 1등을 하고 정작 버그가 있는 도메인 함수들의 **85%가 최솟값 1.5배 이내에 뭉쳐 465개 동점 묶음**을 만들었습니다. 그 결과 정답이 **89위·118위**로 밀려났습니다([01 대조분석 §3](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md#L85)).

---

## 2. Grep 수준 정밀도를 `<20ms`에: Trigram Inverted Index

### 2.1 왜 일반 단어 인덱스(FTS)로는 정규식 검색이 안 되는가?
FTS5 같은 단어 인덱스는 공백이나 `_`로 단어를 자르기 때문에 `PromoteExecutables` 같은 전체 단어는 잘 찾지만, `.*Exec.*tx`나 `mu\.Lock\(` 같은 **임의 부분 문자열·특수문자·정규식 패턴**은 찾지 못합니다. 반대로 1만 개 파일을 매번 RE2 정규식으로 전수 스캔하면 너무 느립니다.

### 2.2 Russ Cox의 Code Search Trigram 원리
Google Code Search의 창시자 Russ Cox가 정립한 기법으로, 파일 본문을 **연속된 3글자 조각(Trigram)** 으로 쪼개 역인덱스(`file_trigrams`)를 만듭니다.

1. **인덱싱 단계 (빌드 시 1회)**:
   예를 들어 파일 #12에 `"PromoteExec"`라는 문자열이 있다면, 3글자 창을 한 칸씩 밀며 Trigram을 뽑습니다.
   - `"Pro"`, `"rom"`, `"omo"`, `"mot"`, `"ote"`, `"teE"`, `"eEx"`, `"Exe"`, `"xec"` → 각 Trigram의 포스팅 리스트(Posting List)에 파일 ID `12`를 기록합니다.
2. **포스팅 리스트 압축 (Roaring Bitmap / Delta-Varint)**:
   `file_trigrams(view_gen, layer, trigram, posting_roaring)`에는 정렬된 `file_id` 목록이 Roaring Bitmap 또는 Delta-Varint로 초고밀도 압축 저장됩니다. (예: 10,000개 파일 중 특정 Trigram이 든 파일 200개를 비트맵 `AND` 연산하면 나노~마이크로초 만에 교집합 산출!)
3. **질의 단계 (`<20ms`)**:
   사용자가 정규식 `Promote.*Exec`을 입력하면:
   - 정규식 AST에서 반드시 포함되어야 하는 리터럴 Trigram 식을 추출합니다:
     `("Pro" AND "rom" AND "omo" AND "mot" AND "ote") AND ("Exe" AND "xec")`
   - `file_trigrams`에서 위 집합의 교집합을 구하면 전체 파일의 **1~5%** 만 후보로 남습니다!
   - 그 1~5% 후보 파일만 `file_blobs`에서 읽어 실제 RE2 정규식을 실행하고, 매칭된 바이트 오프셋을 `idx_sym_file_span(view_gen, file_id, start_byte, end_byte)` 이진 탐색으로 가장 안쪽 선언 심볼에 매핑한 뒤, 해당 라인의 그래프 엣지(`calls`, `writes_field` 등)를 조인합니다.

```mermaid
flowchart LR
  RX["정규식 질의: Promote.*Exec"] --> AST["필수 Trigram 논리식 추출"]
  AST --> POST["file_trigrams 교집합 (Roaring/Delta-Varint)"]
  POST -->|"전체 파일의 1-5%만 생존"| BLOB["후보 file_blobs zstd 디코딩"]
  BLOB --> RE2["RE2 정규식 정확 매칭 (100% Grep Parity)"]
  RE2 --> SPAN["line_offsets + symbol span 매핑 + 라인 엣지 조인"]
```

- **효과**: 100% `grep`/`ripgrep` 동일 정밀도, 메모리 상주량 **95% 절감**, 콜드 스타트 **3~29초 → <50ms**!

---

## 3. 선언 전용 FTS5 (`symbol_fts`)

정규식이 아닌 키워드·식별자 검색에는 SQLite 내장 전문 검색 엔진인 FTS5(BM25 기반)를 씁니다.
- **기존 문제**: 현행 `nodes_fts`는 `Statement` 노드(76.8%)와 `Commit`/`Hunk`까지 전부 색인해 4.59 MB로 비대했고 노이즈가 컸습니다.
- **Option C 설계 (`symbol_fts`)**:
  - `symbols`의 선언 단위만 색인해 크기를 **4.59 MB → ~0.9 MB (−80%)** 로 줄입니다.
  - `tokenize = 'unicode61 tokenchars ''_'''`: 밑줄(`_`)을 토큰 구분자로만 버리지 않고 식별자 일부로도 취급하게 하며, `search_tokens` 컬럼에 camelCase(`PromoteExecutables` → `promote executables`)와 snake_case를 미리 분리해 담아 부분 키워드 매칭을 완벽히 지원합니다.

---

## 4. 평탄한 PageRank 붕괴를 해결하는 Provenance-Weighted HITS

### 4.1 왜 PageRank는 코드 그래프에서 망가지는가?
[score.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/score/score.go#L88-L171)가 사용하는 표준 PageRank는 *"나를 가리키는 노드가 많고, 그 노드의 점수가 높을수록 내 점수도 높다"* 는 웹 페이지 모델입니다.
하지만 코드에서는 정반대 현상이 벌어집니다:
- `log.Error()`, `fmt.Errorf()`, `ctx.Done()`, `metrics.Inc()` 같은 **범용 유틸리티(Sink/Utility)** 는 수백 개 함수에서 호출되므로 모든 점수를 빨아들이는 블랙홀이 됩니다.
- 반대로 정작 비즈니스 로직이 집약된 핵심 핸들러나 도메인 함수들은 들어오는 엣지가 1~3개뿐이라, 85%의 함수가 최솟값 근처에 몰려 **변별력이 0**이 됩니다(465개 동점 묶음).

### 4.2 HITS (Authority & Hub) + Provenance 감쇠 + 허브 페널티

**HITS (Hyperlink-Induced Topic Search)** 는 모든 노드에 두 가지 점수를 따로 부여합니다:
- **Authority ($a_v$)**: 얼마나 신뢰할 수 있는 노드들로부터 많이 호출/참조되는가? ("진짜 핵심 서비스/도메인 대상인가?")
- **Hub ($h_u$)**: 얼마나 많은 다른 함수들을 두루 호출하고 연결하는가? ("여기저기 부르는 조율자/라우터인가?")

Option C는 여기에 **두 가지 코드 도메인 특화 보정**을 더합니다([01 대조분석 §4 방안 4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md#L116)):
1. **Provenance 가중치 ($w_e$)**: 엣지의 근거 강도에 따라 가중치를 다르게 줍니다.
   - `certain` (컴파일러 확정 호출): `1.0`
   - `static_may` (VTA 동적 디스패치): `0.7`
   - `type_hierarchy` (CHA 추론): `0.25`
2. **허브 감점 공식**:
   $$\text{StaticScore}(v) = \frac{\text{authority}(v)}{1 + \text{hub}(v)}$$

#### Worked Numeric Example (왜 로거와 범용 래퍼가 밀려나는가?)
- **함수 A (`log.Info`)**: 300곳에서 호출되어 `authority = 0.80`이지만, 동시에 내부에서 포맷터·출력기·훅 50개를 호출하는 거대 허브(`hub = 1.50`)라면?
  → $\text{Score}(A) = \frac{0.80}{1 + 1.50} = \mathbf{0.32}$ (자동 감점!)
- **함수 B (`TxPool.PromoteExecutables`)**: 핵심 진입점 4곳에서만 호출되지만(`authority = 0.72`), 유틸리티처럼 사방에 연결된 허브가 아니라면(`hub = 0.20`)?
  → $\text{Score}(B) = \frac{0.72}{1 + 0.20} = \mathbf{0.60}$ (상위 랭크!)

---

## 5. 질의 맞춤형 2~3-Hop 탐색: Query-Seeded PPR

HITS 점수가 아무리 좋아도 **"질의와 무관한 정적 점수"** 라는 한계가 남습니다. 예를 들어 사용자가 *"논스(nonce) 재정렬 버그"* 를 묻는다면, 결제 모듈의 권위 높은 함수가 아니라 **논스 관련 시드 함수 주변**이 높은 점수를 받아야 합니다.

### 동작 원리 (HippoRAG 아이디어 차용)
1. **시드 주입 (Seed Injection)**: Stage 1(Trigram/FTS5/Vector)에서 찾은 상위 $K$개 심볼에 초기 확률 질량(개인화 벡터 $p$)을 실어줍니다. (나머지 노드는 $0$!)
2. **Root-Cause 친화적 전이 확률**: 엣지 종류에 따라 무작위 행보(Random Walk)가 흘러가는 비율을 다르게 설정합니다([01 대조분석 §4 방안 4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md#L117)):
   - 데이터 상태 변경 `writes_field`: **1.5×** (버그 원인은 상태를 잘못 고치는 곳에 있는 경우가 많음)
   - 에러 전파 `propagates_error`: **1.4×**
   - 동시성 `triggers` / `runs_under_lock`: **1.3×**
   - 직접 호출 `calls`: **1.0×**
   - 단순 타입 참조 `uses_type`: **0.4×**
3. **2~3 Step Power Iteration**: 각 단계마다 $(1 - \alpha)$ 확률로 시드 노드로 점프(Teleport)하면서 2~3번만 행렬-벡터 곱을 수행합니다. 경량 인접 CSR 배열 위에서 수행하므로 **< 2 ms** 만에 질의 문맥에 꼭 맞는 2~3-hop 연관 심볼 순위가 나옵니다.
4. **Production-First + `related_tests` 슬롯 격리 (Decision D6)**: 기본 탐색은 `layer = 'production'`만 걸어 테스트/생성 코드 노이즈를 원천 차단하고, 관련 테스트는 별도 `related_tests` 슬롯에 3~5개 ID만 첨부합니다.

---

## 6. `code_impact` `<1ms`의 비밀: Depth-3 Precomputed Reachability

현행 [sqlite_reader.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/sqlite_reader.go#L444-L490)의 `neighborhoodFrom`은 매번 SQL `WHERE dst IN (...)` 쿼리를 hop 수만큼 반복 실행합니다. 호출자가 많은 핵심 구조체를 depth=3으로 펼치면 수천 개 ID를 `IN (...)` 청크로 쪼개 SQLite를 여러 번 왕복해야 합니다.

Option C의 `reach_index` 테이블은 빌드 말미에 `layer='production'` 심볼마다 **역방향(나를 직·간접적으로 부르는) 의존자 집합**을 미리 계산해 패킹해 둡니다([02 설계서 §5.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L585-L595)):
- `d1_pks`: 1-hop 직접 호출자/의존자 `uint64[]` 바이너리 블롭
- `d2_pks`: 2-hop 간접 의존자 `uint64[]` 바이너리 블롭 (상한 캡 + `truncated` 플래그)
- `d3_count`: 3-hop 전체 폭발 반경(Blast Radius) 개수

질의 시에는 BFS를 도는 대신 **`reach_index`에서 PK 1행만 읽어(O(1)) 언패킹**하면 끝나므로 `gortex` 기준 **p95 0.76ms** 수준의 즉각 응답이 가능합니다.

---

## 7. Root-Cause 최단 경로 가속: ALT Landmarks & A*

*"이 HTTP 핸들러(`s`)에서 출발해 DB 상태를 망가뜨리는 함수(`t`)까지 가는 가장 짧은 원인 경로를 찾아라"* 같은 두 노드 간 경로 탐색에서, 일반 BFS나 Dijkstra는 목표 방향을 모른 채 사방으로 퍼져나가 수만 개 노드를 방문합니다.

### ALT (A*, Landmarks, Triangle Inequality) 직관
지도에서 서울(`s`)에서 부산(`t`)까지 가는 최단 경로를 찾을 때, **거점 도시(Landmark) 대전(`L`)** 까지의 거리를 미리 표로 갖고 있다고 해봅시다.
- 그래프 거리에서 **삼각부등식**이 항상 성립합니다:
  $$d(L, t) \le d(L, v) + d(v, t) \implies d(v, t) \ge |d(L, t) - d(L, v)|$$
- 따라서 임의의 중간 노드 $v$에서 목표 $t$까지 남은 최소 거리(허용 가능한 하한 휴리스틱 $h(v)$)를 **16개 랜드마크 중 최댓값**으로 $O(1)$ 만에 구할 수 있습니다:
  $$h(v) = \max_{L \in \{L_1..L_{16}\}} \max\Big( d(v, L) - d(t, L),\; d(L, t) - d(L, v) \Big)$$

#### Worked Example
`reach_index`의 `landmark_fwd` / `landmark_rev`에 각 노드별 16개 랜드마크까지의 거리(`16 x uint16 = 32 bytes`)가 저장되어 있습니다.
- 랜드마크 $L_1$에 대해 $d(L_1, t) = 9$, 현재 탐색 후보 $v_1$은 $d(L_1, v_1) = 3$, $v_2$는 $d(L_1, v_2) = 8$이라면:
  - $v_1$의 목표까지 남은 최소 거리 $h(v_1) \ge |9 - 3| = \mathbf{6}$
  - $v_2$의 목표까지 남은 최소 거리 $h(v_2) \ge |9 - 8| = \mathbf{1}$
- A* 우선순위 큐($f = g + h$)는 목표와 방향이 맞는 $v_2$ 쪽만 집중 탐색하고 엉뚱한 방향($v_1$)을 탐색하지 않습니다! (하한이므로 **최단 경로 100% 보장**!)

---

## 8. Continuous-$\alpha$ Hybrid Fusion (RRF 대비 장점)

키워드 검색(BM25/FTS5) 목록과 의미 검색(Vector KNN) 목록을 합칠 때 기존 CKS는 **RRF (Reciprocal Rank Fusion)** 를 썼습니다([ACCURACY-ROADMAP.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/ACCURACY-ROADMAP.md#L39-L41)):
$$\text{RRF}(d) = \sum_{r} \frac{w_r}{60 + \text{rank}_r(d)}$$

### RRF의 한계
RRF는 **순위(1위, 2위, 3위)만 보고 원래 점수의 격차를 버립니다.**
- 예를 들어 `PromoteExecutables`처럼 식별자 이름이 100% 정확히 일치해 BM25 점수가 2위보다 **10배** 높은 압도적 1등이어도, RRF에서는 그냥 `1/61`과 `1/62`로 거의 같은 취급을 받습니다. 그래서 벡터 검색 1~2위에 밀려 순위가 뒤집히는 사고가 납니다.

### Continuous-$\alpha$ 가중 융합 + 11-시그널 리랭커
Option C는 점수 분포를 min-max/z-score로 정규화한 뒤, 질의 성격(Exact / Regex / NL 한국어 증상)에 따라 연속 가중치 $\alpha \in [0, 1]$를 조절합니다:
$$\text{Score}(d) = \alpha \cdot \widehat{\text{Lexical}}(d) + (1 - \alpha) \cdot \widehat{\text{Vector}}(d)$$
- **Exact/식별자 질의**: $\alpha \approx 0.85$ (Tier-0 정확 이름 단락 평가 우선)
- **한국어 증상/개념 질의**: $\alpha \approx 0.25$ (BGE-M3/Qwen3 등 다국어 임베딩 비중 확대)
- 이후 상위 후보에 **Gortex식 11-시그널 리랭커**(BM25, Vector, HITS $\text{authority}/(1+\text{hub})$, PPR, Co-change 이력, File Coherence, Generated/Test 감점, File Diversity 등)를 통과시켜 최종 시드를 확정합니다([01 대조분석 §2.2](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/01-comparative-analysis-cks-vs-gortex.md#L40)).

---

## 9. 트레이드오프 요약

- `reach_index`와 `landmark_fwd/rev` 사전 계산은 빌드 말미에 약간의 CPU 시간(보통 수백 ms)과 소량의 디스크 공간을 추가합니다. 하지만 빌드 1회 비용으로 수천 번의 `code_impact`와 Root-Cause 탐색을 `<1~2ms`로 바꾸므로 압도적으로 유리합니다.
- Trigram 인덱스는 1~2글자 초단문 검색(`"id"`)에는 Trigram(3글자)을 뽑을 수 없어 `symbol_fts`나 짧은 `file_blobs` 스캔으로 폴백합니다. 이 경계를 **Query Router**가 자동으로 분기 처리합니다.
