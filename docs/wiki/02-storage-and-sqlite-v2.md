# 02. 저장소 아키텍처와 SQLite v2 물리 최적화

> **이 문서의 목표**: 왜 현행 `graph.db`가 509개 Go 파일만으로 **97.4 MB**(파일당 196 KB)까지 불어났는지 SQLite 내부 엔진(B-Tree, RowID, 페이지 캐시) 수준에서 이해하고, Option C의 **SQLite v2.0 정규화 스키마**가 어떻게 디스크를 **−75~80%** 줄이고 쿼리 지연을 서브밀리초로 낮추는지 완전히 익힙니다.

---

## 1. 직관적 배경: 도서관 서고의 비극

코드를 500개 파일만 넣었는데 DB가 100MB 가까이 되는 상황을 도서관에 비유해 봅시다.

1. **책 1권(파일)을 복사해서 문장마다 서고에 따로 꽂아둔 꼴**: 같은 파일 안에 함수와 `if`문, 함수 호출문 84개가 들어있는데, 이 조각들을 각각 독립 카드(`nodes`)로 만들고 원문 텍스트(`blobs`)도 84번 중복 복사했습니다.
2. **대출 기록 카드마다 책 소개서 전문을 베껴 적은 꼴**: PR #74가 파일 500개를 수정했다면, 500개 심볼 행(`node_prs`)마다 똑같은 PR 제목과 요약 문장을 500번 복제했습니다.
3. **색인 카드에 가나다순 이름만 있고 찾을 주소가 반만 적힌 꼴**: `edges` 인덱스에 출발지(`src`)만 적혀 있고 엣지 종류(`type`)가 빠져 있어서, 사서가 `src`를 찾은 뒤에도 책장(`edges` 본문 테이블)을 매번 다시 열어 확인해야 했습니다.

이 세 가지가 겹쳐 현행 `knowledge-system`의 `graph.db`는 유사 규모의 `gortex` 대비 **노드 수 7.8배, 디스크 5~6배**를 소비하고 있었습니다.

---

## 2. SQLite 내부 엔진 원리 (기초부터 이해하기)

SQLite는 단순한 파일이 아니라 **4 KB 고정 크기 페이지(Page)** 들로 이루어진 **B-Tree(Balanced Tree)** 엔진입니다. 이를 이해하면 Option C의 모든 `CREATE TABLE`과 `PRAGMA`가 왜 그렇게 작성되었는지 한눈에 보입니다.

### 2.1 RowID 테이블 vs `WITHOUT ROWID` 테이블

#### 기존 방식의 한계 (일반 RowID 테이블)
SQLite에서 `CREATE TABLE edges (src TEXT, dst TEXT, ..., PRIMARY KEY (src, dst))`처럼 일반 테이블을 만들면, SQLite는 내부적으로 **숨겨진 64비트 정수 `rowid`** 를 진짜 PK로 삼아 B-Tree를 하나 만들고, 사용자가 선언한 `PRIMARY KEY`를 위해 **별도의 보조 인덱스 B-Tree** 를 하나 더 만듭니다.

```text
[일반 RowID 테이블에서 PK로 조회할 때 — 2번 트리 탐색!]
1단계: PK 보조 인덱스 B-Tree 탐색  (src, dst) ──▶ rowid=4821 발견
2단계: 본문 테이블 B-Tree 재탐색     rowid=4821  ──▶ 실제 행 데이터(line, provenance) 획득
```

- 조회할 때마다 B-Tree를 **두 번** 타야 하므로 디스크/캐시 페이지 I/O가 2배 듭니다.
- 게다가 `edges` 데이터와 PK 인덱스 데이터가 디스크에 **이중 저장**됩니다.

#### `WITHOUT ROWID`의 원리
테이블 선언 끝에 `WITHOUT ROWID`를 붙이면, SQLite는 숨겨진 `rowid`를 없애고 **선언한 `PRIMARY KEY` 순서 자체로 본문 B-Tree를 클러스터링(정렬 저장)** 합니다.

```text
[WITHOUT ROWID 테이블 — 1번 트리 탐색 + 범위 스캔 인접성!]
단일 B-Tree: (view_gen, src_pk, kind_id, dst_pk, line, dispatch_kind) ──▶ 같은 위치에 데이터 바로 저장!
```

- **인덱스 1개 제거 + I/O 50% 감소**: `edges`처럼 항상 `(view_gen, src_pk, kind_id)` 접두사로 탐색하는 테이블에서는, 같은 함수에서 나가는 모든 엣지가 **디스크의 같은 4 KB 페이지에 나란히 모여 있어** 단 1번의 B-Tree 탐색과 순차 페이지 읽기로 끝납니다.
- **트레이드오프**: `WITHOUT ROWID`는 행 크기가 매우 크면(수 KB의 `BLOB`/`TEXT`) B-Tree 1페이지에 들어가는 키 수가 줄어들어 효율이 떨어집니다. 따라서 Option C는 `file_blobs`(대용량 `content_zstd` 포함)나 `symbols`(긴 `signature`/`doc_summary` 포함)에는 일반 `INTEGER PRIMARY KEY`(RowID 별칭이라 1번 탐색!)를 쓰고, 행이 작고 PK 조회가 핵심인 `edges`, `stmt_facts`, `file_deps`, `file_trigrams`, `reach_index`, `chunk_symbol_links`에만 `WITHOUT ROWID`를 적용합니다([02 설계서 §5.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L440-L682)).

### 2.2 정수 대리키 (`sym_pk`)의 위력

현행 [schema.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/schema.sql#L7-L79)에서는 `nodes.id`와 `edges.src`/`edges.dst`가 16~64바이트 `TEXT` 문자열입니다. `edges`가 172,326행이고 인덱스가 3개라면:
- 문자열 키가 테이블 본문과 인덱스 3곳에 반복 저장되므로 **키 문자열 저장만으로도 수십 MB**를 잡아먹고, 문자열 비교(`memcmp`)가 CPU 캐시 라인을 넘깁니다.

Option C에서는 `symbols.sym_pk INTEGER PRIMARY KEY`(8바이트 정수, 실제 작은 값은 SQLite varint로 1~4바이트만 차지!)와 `file_id`, `kind_id` 정수 대리키를 도입합니다.
- **효과**: `edges`와 4개 커버링 인덱스의 크기가 **60% 이상 축소**되고, 더 많은 행이 4 KB 페이지와 CPU L1/L2 캐시에 들어가 조인과 BFS 속도가 극적으로 빨라집니다.
- 한편 전역 식별자와 Vector/History 조인용 불변 키로는 `symbols.symbol_id` (`TEXT`, Universal SymbolID v2)를 별도로 유지해 안정성과 성능을 양립시킵니다.

### 2.3 복합 커버링 인덱스 (Composite Covering Index)

현행 [schema.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/schema.sql#L80-L82)과 [sqlite_reader.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/sqlite_reader.go#L537-L543)의 문제:
```sql
-- 현행 As-Is: 단일 컬럼 인덱스만 존재!
CREATE INDEX idx_edges_src ON edges(src);
-- 실제 쿼리:
SELECT id, src, dst, type, line, ... FROM edges WHERE src IN (...) AND type IN ('calls', ...);
```
`idx_edges_src`를 타고 `src`에 해당하는 500개 행을 찾은 뒤에도, `type`과 `line`을 확인하려면 **매번 `edges` 본문 테이블을 뒤져야(Random Table Lookup)** 합니다.

Option C의 해법은 **질의가 요구하는 필터와 출력 컬럼을 모두 인덱스에 넣는 것**입니다([02 설계서 §5.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L552-L557)):
```sql
-- 역방향 탐색(Callers / Field Writers / Impact) 전용 커버링 인덱스
CREATE INDEX IF NOT EXISTS idx_edges_dst_cover
  ON edges(view_gen, is_cross_layer, dst_pk, kind_id, src_pk, line, provenance);
```
이 인덱스가 있으면 *"특정 함수(`dst_pk`)를 호출(`kind_id=1`)하는 운영 코드(`is_cross_layer=0`)의 호출자(`src_pk`)와 줄번호(`line`), 신뢰도(`provenance`)를 알려달라"* 는 쿼리가 **`edges` 본문을 단 한 번도 읽지 않고 인덱스 B-Tree 리프 스캔만으로 완료**됩니다 (`EXPLAIN QUERY PLAN` 기준 `USING COVERING INDEX`).

### 2.4 SQLite 연결 `PRAGMA` 튜닝과 `PreparedStmt` · `Bulk-Droppable Index`

현행 [sqlite.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/sqlite.go#L56-L79)은 `Open()`에서 `WAL`과 `synchronous=NORMAL`을 적용했지만, `OpenReadOnly()`에는 메모리/캐시 최적화가 빠져 있었습니다. Option C는 다음 튜닝을 표준화합니다.

| 설정 / 기법 | 동작 원리 | 왜 빠르고 안전한가? (트레이드오프) |
|---|---|---|
| **`PRAGMA journal_mode = WAL`** | 쓰기를 본 DB 파일에 바로 덮어쓰지 않고 `-wal` 로그에 순차 기록 | **읽기(Reader)와 쓰기(Writer)가 서로 잠그지 않고 동시 실행**. (단, `-wal`/`-shm` 사이드카 파일 생성) |
| **`PRAGMA synchronous = NORMAL`** | WAL 모드에서 매 트랜잭션마다 OS `fsync()`를 강제하지 않고 체크포인트 시점에만 동기화 | 앱 크래시는 안전, 정전 시 마지막 커밋만 유실 가능 → **재빌드 가능한 코드 그래프에는 압도적 쓰기 가속** |
| **`PRAGMA mmap_size = 268435456`** (256 MB) | OS 가상 메모리에 DB 파일을 직접 매핑해 `read()` 시스템콜·커널→유저 버퍼 복사 제거 | **Zero-Copy 읽기 스캔**. 100MB 이하 DB는 전체가 페이지 캐시에 올라 인메모리 DB에 근접한 속도 |
| **`PRAGMA cache_size = -65536`** (64 MB) | 음수 값은 KiB 단위. SQLite 연결당 64 MB 인메모리 페이지 캐시 할당 | 기본값(~2MB) 대비 B-Tree 상위/중간 노드의 캐시 히트율 99%+ 유지 |
| **`PRAGMA temp_store = MEMORY`** | `ORDER BY`, `GROUP BY`, 임시 B-Tree를 디스크 임시 파일 대신 RAM에 생성 | 정렬·집계 쿼리 시 디스크 I/O 제거 |
| **`PreparedStmt` 풀링** | 반복 실행되는 SQL을 미리 바이트코드로 컴파일해 연결별로 캐시 | SQL 문자열 파싱 + 쿼리 플래너 비용(호출당 수십~수백 µs) 제거 |
| **`Bulk-Droppable Indexes`** | 대량 Cold 적재 전에 `idx_sym_*`, `idx_edges_*` 보조 인덱스를 잠시 지우고(Drop), 데이터 삽입 완료 후 한 번에 재구축(`CREATE INDEX`) | 행을 1개 넣을 때마다 B-Tree 인덱스 4~5개를 랜덤 I/O로 갱신하는 대신, **정렬 후 순차 빌드**해 적재 속도 수 배 향상 |

---

## 3. 데이터 폭증 3대 원인의 구조적 제거

### 3.1 파일 단위 `zstd` Blob + `line_offsets` Delta-Varint (84× 중복 제거)

#### 기존 문제 ([schema.sql](file:///Users/wm-it-25_0220/Work/github/knowledge-system/internal/graph/persist/schema.sql#L100-L103))
현행 `blobs(node_id, source)`는 `File`, `Function`, `IfStmt`, `CallSite` 등 모든 노드마다 소스 문자열 조각을 별도 행으로 저장합니다. 509개 파일에 **42,709행(파일당 84배)** 이 저장되어 9.07 MB를 차지하고, [search_code.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/search_code.go#L298-L330)는 이를 파일마다 반복 조회해 힙에 올렸습니다.

#### Option C 해법 (`file_blobs`)
파일 1개당 **딱 1행**만 저장하되, 원문을 `zstd`로 압축하고 각 줄의 시작 바이트 위치(`line_offsets`)를 **Delta-Varint**로 패킹합니다.

```text
예시 파일 (4줄):
Line 1: "package main\n"      -> 시작 바이트 = 0
Line 2: "import \"fmt\"\n"    -> 시작 바이트 = 13   (차이 delta = +13)
Line 3: "func Hello() {\n"    -> 시작 바이트 = 26   (차이 delta = +13)
Line 4: "    fmt.Println()\n" -> 시작 바이트 = 41   (차이 delta = +15)

원시 uint32 저장: [0, 13, 26, 41] -> 4 × 4 = 16 bytes (1만 줄이면 40 KB)
Delta 변환:       [0, 13, 13, 15] -> 모두 128 미만이므로 Varint 각 1 byte = 총 4 bytes! (75%+ 압축)
```

이제 임의의 심볼(`start_byte=26, end_byte=58`)이나 특정 줄 범위(`812~859`)가 필요하면:
1. `file_blobs`에서 해당 파일 1행의 `content_zstd`만 디코딩하고,
2. `content[start_byte:end_byte]` 슬라이스로 $O(1)$ 추출하며,
3. `line_offsets`를 이진 탐색해 바이트 오프셋 ↔ 줄번호를 마이크로초 단위로 상호 변환합니다.

### 3.2 Statement 노드 분리 (`stmt_facts`): 노드 수 76.8% 즉시 감소

#### 왜 `nodes`에 Statement가 들어가면 재앙이 되는가?
현행 [enums.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/types/enums.go#L45-L49)는 `CallSite`, `IfStmt`, `LoopStmt`, `ReturnStmt`, `SwitchStmt`, `BranchStmt`, `CaseClause`, `DeferStmt`, `FuncLit`를 모두 `nodes`에 넣습니다. 509개 파일 기준 43,389개 노드 중 **33,320여 개(76.8%)** 가 문장(Statement) 노드입니다. 이 때문에:
- 선언만 검색하면 되는 `nodes_fts`(4.59 MB)와 `pkg_tree`(4.55 MB)까지 문장 노드로 오염되었습니다.
- 반면 `execution_flow`나 안전성 규칙은 함수 내부 문장의 *실행 순서, 조건/루프 중첩, 락 보유 여부, 대상 심볼*만 알면 됩니다.

#### Option C 해법: `symbols` (선언 전용) + `stmt_facts` (초경량 정수 패킹)
```mermaid
flowchart LR
  OLD["As-Is: nodes 43,389행 (선언 23.2% + 문장 76.8%)"] -->|"분리"| SYM["symbols (선언 전용 ~10,000행) + symbol_fts (-80%)"]
  OLD -->|"경량화"| STMT["stmt_facts (owner_pk, stmt_ord, parent_ord, fact_kind, line, target_pk, flags)"]
  OLD -->|"질의 시 온디맨드"| CFG["file_blobs 슬라이스 -> CFG/PDG 계산"]
```

- `stmt_facts`는 `WITHOUT ROWID` 테이블에 `(owner_pk, stmt_ord)` 순서로 정렬 저장되며, 행당 수십 바이트의 정수/플래그(`in_loop`, `under_lock`, `negated_cond`, `error_branch`)만 담습니다.
- 함수 내부의 정밀한 데이터 의존성(Reaching Definitions)이나 제어 의존성(Postdominator)이 필요할 때만 `file_blobs`에서 해당 함수 소스를 꺼내 온디맨드로 CFG를 만듭니다.

### 3.3 3NF History DAG (`change_requests` + `symbol_changes`)

현행 `node_prs` (13.69 MB, 전체 DB의 **14.1%**)와 `edges`의 `changed_in` (전체의 **63.8%**)을 제3정규형(3NF)으로 분리합니다([02 설계서 §5.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L610-L637)):
- **`change_requests`**: PR/커밋 메타데이터(`cr_id`, `title`, `intent_summary`, `committed_at`)를 **PR당 딱 1행**만 저장합니다. (`committed_at`은 평가 시 미래 PR이 새어나가지 않도록 막는 Anti-Leakage cutoff 필터로 쓰입니다.)
- **`change_request_parents`**: 커밋/PR의 부모-자식 DAG 계보를 저장합니다.
- **`symbol_changes`**: 어떤 `symbol_id`가 어떤 `cr_id`에서 `added/modified/renamed/deleted` 되었는지만 매핑합니다.
- **효과**: `node_prs` **13.69 MB → ~1.5 MB (−89%)**, 동시에 `edges` 테이블에서 `changed_in` 110,000여 개 행이 빠져나가 그래프 탐색 캐시 효율이 급상승합니다.

---

## 4. 무중단 갱신을 위한 `view_generations` Shadow Write & Atomic Swap

증분 빌드나 백그라운드 재색인이 진행되는 도중에 MCP 에이전트가 쿼리를 날리면, 반쯤 지워졌거나 반쯤 쓰인 불완전한 그래프를 읽는 참사가 일어날 수 있습니다. Option C는 이를 `view_generations` 세대 관리로 원천 차단합니다.

```mermaid
stateDiagram-v2
  [*] --> Building: 새 view_gen N+1 생성 state=building
  Building --> VerifyGate: 변경 파일 및 역의존 closure 기록 완료
  VerifyGate --> ActiveSwap: 검증 통과 - 단일 트랜잭션으로 N retired, N+1 active 전환
  VerifyGate --> Quarantine: 검증 실패 - N+1 격리, 기존 N active 무중단 유지
  ActiveSwap --> [*]: Reader는 항상 active 세대만 조회
```

- **Reader 관점**: 모든 조회 쿼리는 현재 `state = 'active'`인 `view_gen` 번호(예: `view_gen = 7`)를 조건으로 읽으므로, 백그라운드에서 `view_gen = 8`을 `building` 상태로 쓰는 동안에도 일관된 스냅샷을 락 경합 없이 읽습니다.
- **Atomic Swap**: 쓰기와 검증(`internal/core/verify`)이 끝나면 단일 짧은 트랜잭션에서 `view_gen = 7`을 `retired`로, `view_gen = 8`을 `active`로 뒤집고, 이후 백그라운드 GC가 `retired` 세대 행을 정리합니다.

---

## 5. 정량 효과 요약 & 트레이드오프

| 지표 (509 Go 파일 / go-stablenet ~1,000 파일) | As-Is (`schema.sql`) | To-Be (`SQLite v2`) | 핵심 근거 |
|---|---|---|---|
| **DB 디스크 크기** | 97.4 MB / ~308 MB | **~18 MB / 45~65 MB (−80%)** | `file_blobs` zstd, `stmt_facts` 분리, 3NF History |
| **FTS5 인덱스 크기** | 4.59 MB (Statement 포함) | **~0.9 MB (−80%)** | `symbol_fts` 선언 전용화 |
| **`node_prs` / 이력** | 13.69 MB (중복) | **~1.5 MB (−89%)** | `change_requests` + `symbol_changes` 3NF |
| **Impact / Caller p95** | 8.8~47.6 ms | **< 2 ms** | `WITHOUT ROWID`, 정수 `sym_pk`, 커버링 인덱스, `reach_index` |

- **트레이드오프**: `file_blobs`가 파일 단위로 `zstd` 압축되므로, 단일 함수 소스를 읽을 때도 해당 파일 전체(보통 수 KB~수십 KB)를 디코딩한 뒤 `start_byte:end_byte`로 잘라야 합니다. 그러나 최신 CPU에서 `zstd` 디코딩 속도는 초당 수 GB에 달해 파일 1개(10 KB) 복원은 수 마이크로초에 불과하며, 디스크 페이지 I/O 감소 이득이 이를 압도합니다. 또한 서버/대규모 팀 환경에서는 동일한 `storage.Store` 계약 뒤에서 **PostgreSQL 16+ (`BIGINT`, `BYTEA`, `TSVECTOR+GIN`, `pgvector`)** 어댑터로 1:1 매핑되도록 설계되었습니다([02 설계서 §5.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L684)).
