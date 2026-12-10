# 05. Safety · Liveness · Anti-Slop과 Single-Turn LLM UX

> **이 문서의 목표**: 왜 LLM이 버그 위치는 98% 찾고도 위험한 동시성 결함과 *Slop 패치*(pr-77 사례)를 만들어냈는지 이해하고, **11대 결정론적 정적 규칙(CFG/Reaching Defs) · 양방향 N:M `chunk_symbol_links` · `ContentText` + `CKX1` · AST Salience Elision · Line-Anchored Body · Lost-in-the-Middle 배치 전략** 을 완전히 익힙니다.

---

## 1. 직관적 배경: 위치는 찾았는데 왜 틀렸는가?

선행 연구([DIRECTION-REVIEW-2026-11-13.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/research/DIRECTION-REVIEW-2026-11-13.md#L28-L36))의 P1 실측 결과는 매우 충격적이었습니다.
- Go 진단 에이전트를 42번 실행한 결과, **41번(97.6%)이나 버그가 있는 파일과 함수 위치를 맞혔습니다.**
- 그런데 **pr-77** 실행에서 에이전트는 *"의도적으로 유지하는 트랜잭션별 tip 캐시를 삭제하라"* 는 치명적인 **Slop Code(그럴듯하지만 시스템 불변식을 파괴하는 코드)** 를 제안했습니다.
- 왜? 코드에는 결과(`tipCache` 사용)만 적혀 있고 **"왜 이 캐시를 지우면 안 되는지(도메인 항목 #132)"** 는 그래프→벡터 역조회 경로가 끊겨 LLM에게 전달되지 않았기 때문입니다.
- 또한 `ckg-4way` 평가([Report.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/system/eval/ckg-4way/Report.md#L37-L42))에서는 바디 없이 구조만 주면 정답률 0%(β), 바디를 주면 83.3%를 맞히지만 **줄번호를 대충 추측하다 10건의 환각(δ)** 을 내고, 응답 크기까지 `ContentBoth` 2중 전송으로 2배 낭비되고 있었습니다.

---

## 2. Safety vs Liveness vs Security vs Logic (전산학적 분류)

Option C는 시니어 엔지니어가 코드 리뷰 시 반드시 확인하는 4가지 정적 위험 축을 명확히 구분해 `safety_findings` 테이블과 MCP 경보 블록에 노출합니다.

| 범주 | 전산학적 정의 (직관) | 대표적인 버그 패턴 |
|---|---|---|
| **Safety (안전성)** | *"나쁜 일(메모리/데이터 오염)은 절대 일어나지 않아야 한다"* | **Data Race**(락 없이 공유 필드 쓰기), **Dangling Pointer/Use-After-Free**, **미보호 상태 변이** |
| **Liveness (활성)** | *"기다리던 좋은 일(진행·해제·응답)은 결국 일어나야 한다"* | **AB-BA Deadlock**(서로 상대 락을 기다림), **고루틴/채널 영구 블로킹 누수**, **루프 내 `defer Unlock` 자가 데드락**, **미대기 Promise** |
| **Security (보안)** | *"신뢰할 수 없는 외부 입력(Source)이 검증(Sanitizer) 없이 위험한 싱크(Sink)에 닿지 않아야 한다"* | **SQL/Command Injection Taint**, **비밀키 로그 노출**, **정수 오버플로 형변환** |
| **Logic / Resource (논리·자원)** | *"제어 흐름·스코프·자원 반환이 의도대로 동작해야 한다"* | **`err` 변수 섀도잉**, **조기 `return` 자원 누수**, **에러 반환값 무시** |

---

## 3. 기반 이론: CFG, Reaching Definitions, Postdominator

`pkg/analysis/rules` ([VALUE-DEPENDENCIES.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/graph/VALUE-DEPENDENCIES.md#L47-L78))와 Option C의 11대 규칙은 모두 아래 세 가지 컴파일러 이론 위에서 **LLM 없이 100% 결정론적으로** 계산됩니다.

1. **CFG (Control Flow Graph, 제어 흐름 그래프)**:
   소스 코드의 줄 순서가 아니라 `if/else`, `for`, `switch`, `return`에 따른 **실제 실행 가능 경로**를 기본 블록(Basic Block) 노드로 연결한 그래프입니다.
2. **Reaching Definitions (도달 정의)**:
   *"5번 줄에서 변수 `err`에 할당된 값(`d1`)이, 중간에 다른 대입(`kill`)을 만나 덮어쓰이지 않고 12번 줄(`return err`)까지 살아남아 도달할 수 있는가?"* 를 고정점(Fixed-Point) 반복으로 계산합니다.
   - `x := err1` → `Gen(d1)`, `Kill(이전 x 정의)`
   - 분기 합류(Join) 지점에서는 두 분기에서 살아남은 정의 집합의 합집합($\cup$)을 취합니다.
3. **Postdominator (후방 지배자) → Control Dependence**:
   *"블록 B에서 정상 종료(Exit)로 가려면 반드시 블록 A를 거쳐야 한다"* 면 A는 B를 Postdominate 합니다. 이를 뒤집으면 *"어떤 `if` 조건문(예: `if isAdmin`)이 이 문장의 실행 여부를 좌우하는가(Control Dependence)"* 를 정확히 판별할 수 있습니다.

---

## 4. Option C의 11대 결정론적 정적 규칙 완전 해부

`stmt_facts` + `LockFacts` + `SSA` + 온디맨드 CFG를 결합해 **Wave 2B**에서 `safety_findings`에 기록하는 11대 규칙([04 실행플랜 §3 Wave 2](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/04-execution-roadmap-plan.md#L105-L108))과 Go 픽스처([03 평가규격 §4](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/03-golden-test-dataset-spec.md#L83-L155)) 예시입니다.

### 4.1 Safety & Liveness (4종)

1. **`LOCK_ORDER_INVERSION` (Liveness — AB-BA 교착상태)**
   - **원리**: 호출 그래프와 `acquires_lock` / `releases_lock`을 따라 **락 획득 순서 방향 그래프**를 만듭니다. 함수 `Transfer`가 `muA -> muB` 순으로 락을 잡고(헬퍼 호출 포함), `Reconcile`이 `muB -> muA` 순으로 잡으면 그래프에 **사이클($\mu_A \leftrightarrow \mu_B$)** 이 탐지됩니다.
2. **`UNPROTECTED_SHARED_WRITE` (Safety — Data Race)**
   - **원리**: 특정 구조체 필드 `l.balance`에 대한 `writes_field` 중 대다수(예: 90%+)가 `accessed_under_lock(muA)`로 보호되는데, `UnsafeReset()`만 락 없이 쓰는 이상치(Outlier)를 발견하면 즉시 경보합니다.
3. **`GOROUTINE_BLOCKING_SEND_NO_CANCEL` (Liveness — 고루틴 누수)**
   - **원리**: `go func() { ch <- v }()` 패턴에서 `ch`가 언버퍼드(크기 0) 채널이고, 송신 지점이 `select { case ch <- v: case <-ctx.Done(): }` 같은 취소 경로로 감싸져 있지 않으면 수신자 종료 시 영구 대기 누수를 경고합니다.
4. **`DEFER_UNLOCK_IN_LOOP` (Liveness — 자가 데드락/자원 고갈)**
   - **원리**: `stmt_facts`에서 `fact_kind = defer`이면서 `flags`에 `in_loop` 비트가 켜져 있고 대상이 `Unlock`이면, 2번째 루프 반복에서 함수가 끝나지 않아 Unlock이 안 된 채 다시 `Lock()`을 호출해 자가 데드락에 걸립니다.

### 4.2 Logic & Resource (4종)

5. **`SHADOWED_ERR` (Logic — Go `:=` 섀도잉)**
   ```go
   func ProcessBlock(raw []byte) (err error) { // 바깥 err (named return)
       if len(raw) > 0 {
           parsed, err := decodeHeader(raw) // 내부 블록 새 err 선언! 바깥 err를 가림(Shadow)
           if err != nil {
               return // 실제 반환되는 건 초기값 nil인 바깥 err (또는 잘못된 상태)!
           }
       }
       return err
   }
   ```
   - **원리**: `go/types` 스코프 객체 ID가 서로 다른 두 `err` 변수가 중첩 블록에 존재하고 바깥 `err`가 반환에 쓰일 때 정확히 포착합니다.
6. **`RESOURCE_LEAK_EARLY_RETURN` (Resource — 조기 반환 누수)**
   - **원리**: CFG에서 `Lock()` 또는 `Open()` 이후 정상 종료 경로에는 `Unlock()`/`Close()`가 존재하지만, 중간 에러 분기의 조기 `return` 경로가 후방 지배하지 않는(누락된) 경로를 탐지합니다.
7. **`DISCARDED_ERROR_RETURN` (Logic — 에러 반환 무시)**
   - **원리**: `error` 타입을 반환하는 호출의 결과가 `_`에 대입되거나 아예 받지 않고 버려진 호출점을 탐지합니다.
8. **`UNGUARDED_STATE_MUTATION` (Logic — 가드 누락 상태 변경)**
   - **원리**: 동일 상태 필드에 대한 다른 쓰기 경로들은 모두 권한/상태 검증 `if` 분기(Control Dependence) 아래에 있는데, 특정 경로만 가드 없이 직접 쓰는 경우를 탐지합니다.

### 4.3 Security (3종)

9. **`TAINT_SQL_INJECTION` (Security — Taint Source→Sink 경로)**
   - **원리**: HTTP 입력/사용자 파라미터(Source)에서 DB `Exec`/`Query` 또는 `exec.Command`(Sink)까지 `value_flow` + CFG Reaching Definitions 경로를 추적하되, 중간에 파라미터 바인딩이나 Sanitizer를 거친 경로는 가지치기(Prune)하고 미검증 경로만 보고합니다.
10. **`SECRET_EXPOSURE_LOG` (Security — 시크릿 로그 유출)**
    - **원리**: 키/토큰/패스워드 관련 변수(`privateKey`, `apiSecret`, `mnemonic`)에서 로거 호출(`log.*`, `slog.*`)로 흐르는 데이터 의존성을 탐지합니다.
11. **`INTEGER_OVERFLOW_UNCHECKED_CAST` (Security — 미검증 정수 형변환)**
    - **원리**: `uint64` → `int64` / `uint32`처럼 비트 폭이 줄거나 부호가 바뀌는 캐스팅 앞에 상한 검사(`if x > math.MaxInt64`) 제어 의존성이 없는 경우를 탐지합니다.

---

## 5. 양방향 N:M `chunk_symbol_links`와 SWE-Shield Anti-Slop

### 5.1 왜 `pr-77`에서 AI가 의도된 캐시를 지웠는가?
기존 CKS([ACCURACY-ROADMAP.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/docs/ACCURACY-ROADMAP.md#L79-L82))에서는 벡터 청크가 `canonical_id` 문자열 1개만 **단방향**으로 들고 있었고, PR/ADR/도메인 불변식 청크는 코드와 연결되지 않은 경우가 대부분이었습니다. 그래서 코드 그래프가 `TxPool.ReorgReset`을 찾아주어도 **"이 함수가 다루는 `tipCache`는 도메인 항목 #132에 의해 재주입 시 유지되어야 한다"** 는 제약을 역조회할 방법이 없었습니다.

### 5.2 N:M 브리지 테이블과 Anti-Slop 1턴 차단
Option C는 `chunk_symbol_links(chunk_id, symbol_id, role, weight, provenance)` N:M 테이블과 역조회 인덱스 `idx_csl_symbol_role(symbol_id, role, weight DESC, chunk_id)`를 도입합니다([02 설계서 §5.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L652-L661)).

```mermaid
flowchart LR
  Q["질의: Reorg 후 트랜잭션이 사라지는 버그"] -->|"Vector -> Graph"| V["vector_chunks (PR/ADR/코드)"]
  V -->|"N:M defines/changes"| SYM["symbols: TxPool.ReorgReset"]
  SYM -->|"Graph -> Vector 역조회 (constrains/motivates)"| CON["도메인 제약 #132: tipCache 삭제 금지!"]
  SYM --> CARD["Single-Turn Context Card"]
  CON --> CARD
```

- **역할(`role`) 구분**: `defines`, `part_of`, `motivates`, `constrains`, `changes`, `describes`, `tests`
- **SWE-Shield 효과**: 사용자가 심볼 이름이나 증상으로 `code_context`를 한 번만 호출해도, 해당 심볼에 `constrains`/`motivates`로 묶인 ADR과 PR 의도가 응답의 `DESIGN_CONSTRAINTS_AND_RATIONALE` 섹션에 자동 첨부되어 Slop 패치를 **1턴 내에 원천 차단**합니다.

---

## 6. LLM-UX & 토큰 경제성 4대 기술

### 6.1 MCP `ContentBoth` → `ContentText` 전환 (즉시 −50% 와이어)
현행 [content.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/content.go#L19-L33)를 보면 `DefaultContentMode = ContentBoth`로 고정되어 있어, 매 도구 응답마다 **동일한 페이로드를 `Content` 텍스트 블록과 `StructuredContent` 객체에 두 번 복제 전송**합니다(`contentCopies() == 2`). 이를 `ContentText`로 바꾸기만 해도 와이어 바이트가 즉시 절반으로 줄어듭니다.

### 6.2 CKX1 탭 구분 와이어 포맷 + 7-Tool Compact Facade
- **7-Tool Facade**: 기존 CKG 18개([registerall.go](file:///Users/wm-it-25_0220/Work/github/knowledge-system/pkg/graph/mcphandlers/registerall.go#L24-L55)) / CKS 33개 도구의 스키마 설명만 매 턴 컨텍스트를 수만 바이트 차지합니다. 이를 7개 Read-Only 핵심 도구(`code_locate`, `code_context`, `code_flow`, `code_impact`, `code_verify_logic`, `code_rationale`, `code_workspace`)로 통합해 초기 스키마 비용을 **−80%** 줄입니다.
- **CKX1 포맷**: Gortex의 `GCX1` (JSON 대비 중앙값 **−27.4% 토큰, 100% 무손실 라운드트립**)을 계승해, 반복되는 `"file":`, `"line":`, `"edge":` JSON 키 대신 헤더 1줄(`CKX1 section=relations fields=dir,edge,provenance,...`)과 탭(`\t`) 구분 행으로 출력합니다.

### 6.3 Salience-Guided AST Body Elision + Line-Anchored Body
`ckg-4way` 실험([Report.md](file:///Users/wm-it-25_0220/Work/github/knowledge-system/system/eval/ckg-4way/Report.md#L37-L96))이 남긴 가장 중요한 역설 두 가지를 동시에 풉니다:
1. **역설 1 (바디 유무)**: 바디가 없으면 정답률이 0%(β) 또는 66.7%(γ)로 떨어지지만, 모든 이웃 함수 바디까지 다 넣으면 3~25K 토큰으로 폭발합니다.
   - **해법 (AST Salience Elision)**: 가장 중요한 **상위 1~3개 핵심 심볼(`CORE_SYMBOLS`)만 원문 전문**을 주고, 주변 호출자/피호출자(`SURROUNDING_GRAPH`)는 Tree-sitter로 **함수 시그니처와 핵심 제어·에러·락·쓰기 라인만 남긴 채** 나머지를 `{ /* 52 lines elided */ }` 스텁으로 접어 **60~70% 토큰을 절감**합니다.
2. **역설 2 (줄번호 환각)**: 바디만 주었던 δ 모드는 높은 통과율(96.7%)에도 불구하고 **10건의 줄번호 환각**을 냈습니다(모델이 본문을 읽고 줄번호를 어림짐작함).
   - **해법 (Line-Anchored Body)**: 모든 원문 줄 앞에 `812| `, `813| `처럼 실제 줄번호 앵커를 직접 박아 넣습니다. LLM은 계산할 필요 없이 눈앞의 `848`을 그대로 인용하므로 **줄번호 환각이 0건**이 됩니다.

### 6.4 Lost-in-the-Middle 회피와 4-Zone 응답 배치

LLM은 긴 입력에서 **맨 앞(Primacy)** 과 **맨 뒤(Recency)** 에 있는 정보는 잘 기억하고, 중간(Middle)에 파묻힌 지시나 경고는 자주 무시하는 **U자형 Attention 편향(Lost-in-the-Middle)** 을 보입니다. Option C의 `code_context` Single-Turn 카드는 이를 역이용해 4개 구역을 전략적으로 배치합니다([02 설계서 §4.1](file:///Users/wm-it-25_0220/.gemini/antigravity-cli/brain/3a54f8ed-8668-4fb6-b24b-5b0f108c2330/02-refactoring-architecture-and-schema.md#L272-L311)):

```mermaid
flowchart TB
  Z1["Zone 1 (최상단 - Primacy Peak): CORE_SYMBOLS Line-Anchored 원문 전문"] --> Z2["Zone 2 (중단 - 압축 영역): SURROUNDING_GRAPH AST-Elided 이웃 및 엣지"]
  Z2 --> Z3["Zone 3 (하단 - Recency Peak): SAFETY_LIVENESS_LOGIC_ALERTS 정적 경보"]
  Z3 --> Z4["Zone 4 (최하단 - Recency Peak): DESIGN_CONSTRAINTS_AND_RATIONALE 절대 준수 제약 + RELATED_TESTS"]
```

- 가장 자주 읽고 수정해야 할 **핵심 코드 전문**은 최상단(Zone 1)에,
- 참조용 맥락인 **주변 그래프**는 가운데(Zone 2)에 압축해 넣고,
- 모델이 수정안을 내기 직전 마지막으로 읽는 최하단(Zone 3~4, Recency Attention Peak)에 **절대 깨면 안 되는 Safety 경보와 PR/ADR 제약(`tipCache 삭제 금지`)** 을 배치해 한 번의 턴으로 시니어 엔지니어 수준의 판단을 이끌어냅니다.
