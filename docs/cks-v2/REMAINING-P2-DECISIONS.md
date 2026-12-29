# 남은 작업 리스트 및 잔류 P2 8건 의사결정 가이드

> **기준 시점**: Wave 6A~6D 완료 기준 (위험 등록부 75건 중 **73건 완료**, `P0 = 0`, `P1 = 0`, **정책 보류 P2 = 2건**: `RR-E1`, `RR-E3`)  
> **범위**: Wave 5.6~5.9(`PR #179`~`#182`, 67건) 및 Wave 6A~6D(`PR #184`~`#188`, 6건) 종결 현황과 최종 보류 2건(`RR-E1`, `RR-E3`)의 실측 근거·재개 트리거를 정리합니다.  
> **연관 문서**: [CKS v2 인덱스](./README.md), [아키텍처 및 스키마](./ARCHITECTURE-AND-SCHEMA.md), [평가 및 검증 결과](./EVALUATION-AND-VERIFICATION.md), [현재 리팩토링 작업표](../spec-driven/REFACTORING-REMAINING-WORKLIST.md), [남은 작업 (운영 원장)](../REMAINING-WORK.md)

---

## 1. 한눈에 보는 잔류 8건 의사결정 매트릭스

| 분류 | ID (원래 ID) | 요약 | 현재 위험도 | 예상 공수 | 권장 결정 | 핵심 재개/착수 트리거 |
|---|---|---|---|---|---|---|
| **대규모 아키텍처 (4건)** | **RR-C1** (`F2`) | 제품(`internal/`)·SDK(`pkg/`) 엔진 통합 완료: `pkg/retrieval/router` 승격·공유, `pkg/cks.Engine` 의도 분류·`OntologyStore()` 노출, `cmd/cks/modecli` `cks.Open(...)` 단일 경로 전환, SQLite/Memory/PostgreSQL 3-백엔드 E2E 검증 | 해소 (Wave 6C~6D 완료) | 완료 | **완료 (단계적 승격 + `cks.Open` 통합)** | — |
| | **RR-C2** (`F3`) | 제품 엔진의 SPI 전면 전환 완료: `pkg/spi/build_ports.go` 포트 4종(`ListFileBlobMeta`/`ListReachEntries` 포함) `sqlite`/`memory`/`postgres` 구현, `merge`/`verify`/`vector.Bridge`/`knowledge`/`composer`/`mcp/facade` 전면 SPI 이관 (`internal/` 비테스트 `.DB()` `19 → 0`건) | 해소 (Wave 6C~6D 완료) | 완료 | **완료 (`internal/` `.DB()` 0건 + 3-백엔드 계약 통과)** | — |
| | **RR-C11** (`F12`) | `scripts/` 평면 디렉터리 정리 완료 (`516`개 `scripts/archive/` 격리, 최상위 `.py` `563 → 70` 88% 감소, [scripts/README.md](../../scripts/README.md) 신설) | 해소 (Wave 6A PR 2 완료) | 완료 | **완료 (후속: 버전 고정 `ruff` 도입)** | Tier 1 스크립트 `ruff` 린트 추가 시 별도 후속 PR 진행 |
| | **RR-C12** (`F13`) | `tools/viewer` `GraphCanvas.tsx` 분할 완료 (`1,448 → 187 LOC`, `components/graph/` 6모듈) + `Atlas.tsx` 직접 `fetch` 2곳 `api.ts` 이관 + 번들 재빌드 | 해소 (Wave 6B 완료) | 완료 | **완료 (Playwright E2E 7/7 + 7/7 PASS)** | — |
| **외부 환경 검증 (1건)** | **RR-D7** (W6 후속) | 실 `clangd 21.0.0` 양성/음성 대조군 로컬 실증 + 4대 서버 opt-in CI 매트릭스(`.github/workflows/lsp-security-matrix.yml`) 구축 및 버전 매트릭스 문서화 | 해소 (Wave 6B 완료) | 완료 | **완료 (`--lsp=off` 기본 유지 + 수동 CI 매트릭스)** | 언어 서버 버전 업그레이드 시 `lsp-security-matrix` 수동 재실행 |
| **기존 사용자 결정 보류 (3건)** | **RR-E1** (`MOD-5`) | 비-Go Tier-A 파서(`py/java/rs/cc`) Tree-sitter 전환 | 매우 낮음 (golden 8/8 `1.0`) | 미측정 (CGO 증가) | **보류 유지** | 실제 코드베이스에서 Pure-Go 렉서 `call_recall` 하락 반례 발생 시 |
| | **RR-E2** (`MINOR-1`) | `plugins/knowledge-manager` 호환 경로 + `operational-preparation` 부분 퇴역 완료 (`11,065`파일 / `387.3 MiB` 제거, `2,743`파일 / `33.8 MiB` 유지) | 해소 (Wave 6A PR 1 완료) | 완료 | **완료 (`2a975e44` 복구·`652ac854` 과거 시험 분리)** | 필요 시 [OPERATIONAL-PREPARATION-RETIRED.json](../spec-driven/OPERATIONAL-PREPARATION-RETIRED.json)로 복구 |
| | **RR-E3** (`N-16`) | `make refactoring-check` 17/18 중 `N-16` (공개키 서명·외부 배포 신뢰 경로) | 없음 (로컬 개인 운영) | 정책·키 발급 중심 | **보류 유지** | 로컬 개인 운영 → **외부 공개 바이너리 서명 배포**로 전환 시 |

---

## 2. 항목 간 의존성 및 분류 구조

```mermaid
flowchart LR
    subgraph W6["트랙 A: 전용 아키텍처 웨이브 (3~5주)"]
        C1["RR-C1: 제품/SDK 엔진 통합"] --> C2["RR-C2: SPI 전면 전환 (SQLite 직결 해소)"]
    end

    subgraph HYG["트랙 B: 저장소·UI 위생 (1~5일)"]
        C11["RR-C11: scripts/ 563개 재편"] -. "원장 10개 경로 제약" .-> E2["RR-E2: 460MB 역사 아카이브 보존"]
        C12["RR-C12: GraphCanvas.tsx 1448 LOC 분할"]
    end

    subgraph ENV["트랙 C: 환경/정책 조건부 대기"]
        D7["RR-D7: 실 LSP 서버 차단키 검증"]
        E1["RR-E1: 비-Go Tree-sitter (CGO)"]
        E3["RR-E3: N-16 공개키 서명 배포"]
    end
```

---

## 3. 항목별 상세 의사결정 시트

### 3.1 `RR-C1` (`F2`): 제품(`internal/`)과 SDK(`pkg/`) 빌드·검색 엔진 이원화

#### 현황 및 실측 근거 (`main@05715b58`)
- **제품 경로 (`internal/`)**:
  - [internal/v2build/build.go](../../internal/v2build/build.go) (`1,090 LOC`)
  - [internal/core/merge/orchestrator.go](../../internal/core/merge/orchestrator.go) (`1,774 LOC`)
  - [internal/retrieval/composer/composer.go](../../internal/retrieval/composer/composer.go) (`5,054 LOC`) + [internal/retrieval/composer/cache.go](../../internal/retrieval/composer/cache.go) (`784 LOC`)
- **공개 SDK 경로 (`pkg/cks/`)**:
  - [pkg/cks/engine.go](../../pkg/cks/engine.go) (`396 LOC`), [pkg/cks/composer.go](../../pkg/cks/composer.go) (`542 LOC`)
- **호출 실측**: `cmd/`와 `internal/` 운영 코드에서 `cks.Open(` 호출은 **0건**입니다.
- **이미 통합 완료된 부분**: 언어 등록(`pkg/scope/all`, `pkg/frontend/all`), 거버넌스(`pkg/governance`), 온톨로지 랭킹(`pkg/ontology`), 언어·도구 레지스트리(`pkg/identity`, `pkg/mcp`).

#### 현재 완화 상태 및 방치 시 위험
- `eval/golden`(50-case `CoreRec=0.906`)과 `eval/sdkconsumer`(`TS-01..05`)가 양쪽 경로를 각각 보호합니다.
- **방치 시 위험**: 검색 랭킹 개선이나 버그 수정 시 `internal/retrieval/composer`와 `pkg/cks`를 이중 관리해야 하며, 외부 SDK 사용자가 제품 수준의 고급 랭킹·캐시(trigram/BM25/hybrid 조합)를 자동으로 공유하지 못합니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (전면 통합)** | `internal/v2build`·`composer` 핵심 엔진을 `pkg/cks`로 승격하고 `cmd/cks`가 `pkg/cks`를 직접 호출 | 2~4주 | 진정한 단일 엔진; SDK와 CLI 100% 동일 품질 | `pkg/` 공개 API 표면 급증(semver 부담), `archlint` `AF-06`(4,500 LOC/fan-out 15) 재설계 필요, 랭킹 미세 회귀 위험 |
| **옵션 B (단계적 승격)** | `pkg/cks`의 읽기/빌드 핵심 커널만 신규 공개 패키지로 점진 승격하고, `eval/golden` + 12-Task 벤치마크 0-회귀 게이트로 단계별 치환 | 3~4주 (2~3개 PR) | 회귀 리스크 분산, `AF-06` 패키지 한도 준수 용이 | 과도기 동안 어댑터 유지 필요 |
| **옵션 C (현행 유지)** | 공통 핵심(거버넌스/온톨로지/파서/스코프/보안)만 `pkg/` 공유 유지, 고급 제품 랭킹은 `internal/`에 유지 | 0일 | 안정성 최대, API 표면 최소 | 이중 엔진 구조 지속 |

#### 권장 결정 및 검증 기준
- **권장**: 현재는 **옵션 C(보류 유지)**, 외부 Go 프로젝트가 `pkg/cks`를 라이브러리로 채택해 제품급 하이브리드 검색을 요구하는 시점에 **옵션 B**를 전용 Wave 6으로 추진합니다.
- **착수 시 검증 기준**: `cmd/`에서 `cks.Open` 직접 호출, `eval/golden` `Δ = 0.000`, `TS-27` `7,394 tok` / p50 `≤ 145 ms`, `archlint --strict-metrics --enforce-no-transitional` 0 위반.

---

### 3.2 `RR-C2` (`F3`): 제품 엔진의 SPI 우회 및 `*sqlite.Store` 직접 결합

#### 현황 및 실측 근거 (`main@05715b58`)
- **직접 SQLite 결합 실측**: `internal/` 내부에 `.DB()` 직접 호출이 **43건** 존재하며, `internal/core/merge/orchestrator.go`와 `internal/retrieval/composer/`가 `pkg/spi` 포트 대신 `*sqlite.Store` 및 원시 SQL(`*sql.DB`)을 직접 실행합니다.
- **이미 SPI로 전환 완료된 부분**: 거버넌스 경로([internal/knowledge/governance.go](../../internal/knowledge/governance.go) 195 LOC, SQL 0문) 및 [adapters/postgres](../../adapters/postgres/store.go)(실 PostgreSQL 18.7 `TS-04` **6/6 PASS**).

#### 현재 완화 상태 및 방치 시 위험
- 단일 사용자 로컬 CLI/MCP 환경은 SQLite가 기본이므로 즉시 장애는 없습니다.
- **방치 시 위험**: `adapters/postgres`와 `pkg/store/memory`가 SPI 계약을 통과해도 CLI/MCP에서 백엔드로 선택할 수 없으며, SQLite 스키마 변경 시 `internal/` 내 원시 SQL 지점을 수동 동기화해야 합니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (`RR-C1`과 연계 전환)** | 소비자별 얇은 읽기/쓰기 포트를 `pkg/spi`에 추가하고 `merge`/`composer`를 SPI 위로 이전 | +1~2주 (`RR-C1` 동반) | CLI/MCP에서 sqlite/postgres/memory 백엔드 전환 가능 | 대량 스캔·FTS5/trigram 추상화 시 지연 증가 위험(벤치마크 선행 필수) |
| **옵션 B (부분 SPI — `merge`만 분리)** | 쓰기 파이프라인(`merge`)만 SPI 배치 포트로 전환, 고성능 읽기(`composer`)는 SQLite 고속 경로 + SPI 폴백 이원화 | 1~1.5주 | 읽기 지연(`69 ms`, Exact `0.08 ms`) 무손실 보장 | 읽기 경로에 SQLite 특화 코드 잔존 |
| **옵션 C (현행 유지)** | 제품은 SQLite 전용 유지, SDK 소비자만 `pkg/spi` + `adapters/postgres` 사용 | 0일 | 현재 최고 성능·안정성 유지 | 제품 CLI의 다중 DB 확장 불가 |

#### 권장 결정 및 검증 기준
- **권장**: **`RR-C1`과 한 묶음으로 판단(현재 보류)**. 제품 CLI/MCP에 PostgreSQL 백엔드 지원 요구가 확정되면 **옵션 B**(고속 경로 보존 + SPI 폴백)를 우선 검토합니다.
- **착수 시 검증 기준**: `memory` 및 실 PostgreSQL 18 백엔드에서 빌드·질의 E2E 통과, SQLite 기준 `TS-27`·`TS-28B` 지연 회귀 0%.

---

### 3.3 `RR-C11` (`F12`): `scripts/` 563개 Python 파일 평면 디렉터리 밀집

#### 현황 및 실측 근거 (`main@05715b58`)
- **실측 규모**:
  - `scripts/` 최상위 `.py` 파일: **563개 (`75,527 LOC`)**, `scripts/` 전체 파일: **1,035개**
  - [Makefile](../../Makefile) + [.github/workflows/ci.yml](../../.github/workflows/ci.yml) 활성 스크립트: **19개** (`17개 .py` + `2개 .sh`)
  - [docs/spec-driven/REFACTORING-PROGRESS.json](../spec-driven/REFACTORING-PROGRESS.json) 원장이 경로를 직접 인용·고정하는 스크립트: **10개**
- **원장 제약**: [scripts/check-refactoring-progress.py](../../scripts/check-refactoring-progress.py)의 `verify_cited_paths`는 원장이 인용한 10개 스크립트 경로가 원래 위치에 존재하거나 [REFACTORING-RETIRED-DOCUMENTS.json](../spec-driven/REFACTORING-RETIRED-DOCUMENTS.json)에 등록되어 있어야 `make refactoring-check`가 통과합니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (전면 재편 + ruff)** | 용도별 하위 디렉터리로 563개 분류, 공용 helper 통합, `ruff` 게이트 추가, 미참조 파일 순차 삭제 | 3~5일 | 장기 탐색성·Python 품질 최고 | `Makefile`, CI, 문서 링크, 퇴역 색인 광범위 수정 필요 |
| **옵션 B (경량 격리 — 권장)** | 원장 인용 10개 + 활성 19개는 현 경로 유지, 나머지 ~530개 과거 평가 스크립트만 보관 하위 디렉터리로 이동 + 색인 문서 추가 + 활성 스크립트에 `ruff` 적용 | 1~2일 | 리스크 극소화, `make refactoring-check`·CI 무파괴, 최상위 파일 수 `563 → 29`로 95% 정리 | 과거 스크립트 내부 상대 경로 일부 보정 필요 |
| **옵션 C (현행 유지)** | `scripts/` 구조 동결 (`RR-E2` 역사 보존 정책과 동일선상) | 0일 | 변경 비용·회귀 리스크 0 | 디렉터리 혼잡 지속 |

#### 권장 결정 및 검증 기준
- **완료 (Wave 6A PR 2)**: 옵션 B 경량 격리를 적용해 `516`개 과거/보관 스크립트를 `scripts/archive/`로 이동하고 `78`개(Tier 1 `33` + Tier 2 `45`, 최상위 `.py` `563 → 70`, 88% 감소)만 유지했습니다. 계층 규칙·13묶음 재개 조건·Tier 1 규약은 [scripts/README.md](../../scripts/README.md)에 문서화했습니다.
- **후속 항목**: 버전을 고정한 `ruff` 린트를 Tier 1 스크립트(`29`개 `.py`)에 도입하고 기존 `subprocess` `timeout=` 미지정 14건을 보완하는 작업은 별도 경량 PR로 분리합니다.
- **검증 결과**: `make docs-check`, `make refactoring-check`, `make manager-test` (272/272), `make sbom`, `make lint`, `make sdk-test`, `make test-race`, `d04_role_assignment.py` (15/15) 통과.

---

### 3.4 `RR-C12` (`F13`): `tools/viewer` 거대 컴포넌트 (`GraphCanvas.tsx` & `Atlas.tsx`)

#### 현황 및 실측 근거 (`main@05715b58`)
- [tools/viewer/src/components/GraphCanvas.tsx](../../tools/viewer/src/components/GraphCanvas.tsx): **`1,448 LOC`** (Canvas 렌더링·줌/팬·노드 선택·호버 툴팁·포스 레이아웃이 단일 컴포넌트에 집중)
- [tools/viewer/src/components/Atlas.tsx](../../tools/viewer/src/components/Atlas.tsx): **`992 LOC`**, [tools/viewer/src/lib/api.ts](../../tools/viewer/src/lib/api.ts) (`568 LOC`)를 우회하는 직접 `fetch()` 호출 **2곳** (`:202` `/api/v2/vector/search`, `:733` `/api/v2/vector/atlas-projection`)
- 보안 항목(`RR-B09` XSS, `RR-B10` LAN 노출, `RR-B19`/`RR-B20` HTTP 상한·옵트인 인증)은 Wave 5.7·5.8에서 완료되었고 Playwright E2E 7/7이 양쪽 뷰어를 검증 중입니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (전면 훅 분할 + API 일원화)** | `GraphCanvas.tsx`를 역할별 커스텀 훅·컴포넌트로 분할 + `Atlas.tsx` `fetch` 2곳 `api.ts` 이관 + 정적 번들 재빌드 | 2~4일 | 프론트엔드 유지보수성·리뷰성 대폭 향상 | React `useEffect` 실행 순서 변경으로 미세 렌더/줌 회귀 가능성, 정적 번들 재생성 필요 |
| **옵션 B (소규모 선행: `api.ts` 일원화만)** | `Atlas.tsx` 직접 `fetch` 2곳만 `api.ts`로 옮겨 인증 헤더/에러 처리 일관화 (`GraphCanvas`는 기능 추가 시 분할) | 반나절 | `RR-B20` opt-in Bearer 인증 확장 시 API 계층 일관성 확보, 회귀 위험 극소 | `GraphCanvas.tsx` 크기(1,448 LOC) 유지 |
| **옵션 C (현행 유지)** | Viewer 기능 추가 시점에 맞춰 리팩토링 | 0일 | 안정적 번들 유지 | 다음 Viewer 변경 시 리뷰 부담 잔존 |

#### 권장 결정 및 검증 기준
- **완료 (Wave 6B)**: `GraphCanvas.tsx` (`1,448 → 187 LOC`, **87% 축소**)를 `tools/viewer/src/components/graph/` 6개 모듈(`graphShapes.ts`, `graphTooltip.ts`, `useGraphData.ts`, `useGraphCamera.ts`, `useGraphSimulation.ts`, `useGraphRenderers.ts`)로 분리하고, `Atlas.tsx` 직접 `fetch()` 2곳을 `tools/viewer/src/lib/api.ts`(`vectorSearch`, `vectorAtlasProjection`)로 일원화했습니다. 정적 번들(`pkg/viewerapi/web_assets/app`)을 재빌드해 `npm run lint`/`typecheck`/`build` 및 `bin/cks viewer`·`bin/cks-viewer` 실 Chromium Playwright E2E **7/7 + 7/7 PASS**로 검증했습니다.

---

### 3.5 `RR-D7` (W6 후속): LSP 실행 차단 설정 키의 실 언어 서버 검증 미수행

#### 현황 및 실측 근거 (`main@05715b58`)
- [pkg/frontend/lspbridge/hardened.go](../../pkg/frontend/lspbridge/hardened.go)는 `--lsp=on` 시 서버별 코드 실행 기능을 끄는 설정·인자(`rust-analyzer`, `jdtls`, `tsserver`, `clangd`)를 주입합니다. 현재 검증은 가짜(fake) LSP 서버 테스트 기준입니다.
- **로컬 머신 설치 실측**:
  - **설치됨**: `clangd` (Apple clangd `21.0.0`) — 즉시 실측 가능
  - **미설치**: `rust-analyzer`, `rustup`, `cargo`, `jdtls`, `typescript-language-server`, `pyright-langserver`
- **핵심 미검증 질문**:
  1. `rust-analyzer`: 저장소 내 `rust-analyzer.toml`이 클라이언트가 보낸 `cargo.buildScripts.enable=false`·`procMacro.enable=false`를 덮어쓰는지 여부
  2. `jdtls`: 저장소 내 Eclipse `.project`/`.factorypath`의 annotation processor가 reconcile 중 실행되는지 여부
  3. `clangd` / `tsserver`: `--enable-config=false` 및 `disableAutomaticTypingAcquisition=true`가 실제 버전에서 마커 파일 생성을 차단하는지 여부

#### 현재 완화 상태
- CLI·SDK 모두 `--lsp=off`가 기본값이며, `--lsp=on` 시에도 격리 `0700` HOME/TMPDIR, 정리된 PATH, `RUSTC_WRAPPER=""`, `CARGO_NET_OFFLINE=1`, 무조건 `-pgid` 프로세스 그룹 종료(`RR-A9`)가 적용됩니다. [docs/graph/ARCHITECTURE.md](../graph/ARCHITECTURE.md)도 `--lsp=on`은 신뢰 저장소 전용임을 명시합니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (Docker/CI 실 서버 매트릭스)** | 컨테이너/수동 워크플로에 4대 언어 서버를 설치하고 대조군(설정 OFF→실행 / 설정 ON→미실행) 실측 테스트 구축 + 지원 버전 범위 문서화 | 1.5~2일 | 4대 서버 실행 차단 키의 실증적 보안 보증 확보 | Docker/외부 다운로드 필요, 서버 버전 업그레이드마다 추적 필요 |
| **옵션 B (`clangd`만 로컬 선행 실측 + 나머지 보류)** | 설치된 `clangd`에 대해서만 `.clangd` 악성 설정 차단 대조군 테스트 추가; 나머지는 서버 도입 시 검증 | 반나절 | 추가 설치 0건으로 4개 중 1개 즉시 실증 | `rust-analyzer`/`jdtls`의 핵심 질문은 미해소 |
| **옵션 C (보류 유지 + 문서 정책 고정)** | `--lsp=on`을 신뢰 저장소 전용 opt-in 기능으로 정책 고정하고 실 서버 매트릭스는 보류 | 0일 | 외부 툴체인 유지보수 비용 0 | 비신뢰 저장소 `--lsp=on` 시나리오는 미보증 |

#### 권장 결정 및 검증 기준
- **완료 (Wave 6B)**: [pkg/frontend/lspbridge/hardened_live_test.go](../../pkg/frontend/lspbridge/hardened_live_test.go)에 실 `clangd` 양성/음성 대조군 테스트(`.clangd` 프로젝트 설정 차단 + `compile_commands.json`/`--query-driver` 가짜 컴파일러 실행 차단)와 `CKS_LIVE_LSP_MATRIX=1` 4대 서버 매트릭스 테스트(`clangd`, `rust-analyzer`, `typescript-language-server`, `jdtls`)를 추가하고, opt-in [.github/workflows/lsp-security-matrix.yml](../../.github/workflows/lsp-security-matrix.yml) (`workflow_dispatch`) 및 [docs/graph/ARCHITECTURE.md](../graph/ARCHITECTURE.md) 버전 매트릭스를 구축했습니다. 로컬 Apple `clangd 21.0.0` 양성/음성 대조군 2/2 PASS 확인 완료.

---

### 3.6 `RR-E1` (`MOD-5`, `D-1`): 비-Go Tier-A 파서(`py/java/rs/cc`)의 Tree-sitter 전환 보류

#### 현황 및 실측 근거 (`main@05715b58`)
- [adapters/treesitter-cgo](../../adapters/treesitter-cgo/backend.go) 격리 서브모듈은 TS/TSX/JS/JSX만 지원(`go test -race` PASS)하며, 루트 모듈은 **Pure-Go (`CGO_ENABLED=0`, 금지 CGO 의존성 0건)**를 유지합니다.
- `python`, `java`, `rust`, `c/c++`은 Pure-Go 렉서 + 선택적 Tier-B LSP 조합으로 동작하며, `eval/golden` **8/8 언어 Verifier 전부 `call_recall = 1.0000`, `misresolved = 0`**입니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (보류 유지 — 권장)** | 2026-12-11 결정 유지; 실제 코드베이스에서 렉서 정확도 실패 반례가 나올 때만 재개 | 0일 | Pure-Go 단일 바이너리(`S-04`)·크로스 컴파일·빌드 속도 완전 보존 | 복잡한 매크로/제네릭/중첩 문법에서 미발견 오탐 가능성(추정) |
| **옵션 B (격리 CGO 어댑터 확장)** | `adapters/treesitter-cgo`에 `py/java/rs/cc` 문법 추가 + 어려운 골든 픽스처 신설 (루트 모듈 Pure-Go 유지) | 1~2주 | 복잡한 비-Go 구문 AST 정확도 향상 | CGO 의존성·네이티브 컴파일러·CI 매트릭스 부담 증가 |

#### 권장 결정
- **권장**: **옵션 A (보류 유지)**. 실제 타깃 프로젝트에서 Pure-Go 렉서가 놓치는 재현 가능한 골든 반례가 수집되었을 때만 `adapters/treesitter-cgo` opt-in 확장으로 착수합니다.

---

### 3.7 `RR-E2` (`MINOR-1`, `D-2`): 호환 경로(`plugins/knowledge-manager`) 및 과거 평가 기록(`operational-preparation`) 유지

#### 현황 및 실측 근거 (`main@05715b58`)
- [plugins/knowledge-manager](../../plugins/knowledge-manager/README.md): **`660 KB`**. Wave 5.7(`RR-D4`)에서 v2 기본 엔진으로 이미 정렬 완료(`make manager-test` **272/272 PASS**). 기능적 부채는 해소되었고, 남은 것은 호환 플러그인 유지 여부뿐입니다.
- [docs/spec-driven/operational-preparation](../spec-driven/operational-preparation): **`13,808`개 추적 파일, 디스크 `460 MB`**.
  - 내부의 `stdout.jsonl.gz` (`18.1 MB`)가 `safefs` 16 MiB 상한을 넘어 이 저장소 자체를 `cks build`할 때마다 1건의 `skipped_files` 경고를 발생시킵니다.
  - `docs/spec-driven/REFACTORING-PROGRESS.json` 및 `make refactoring-check`의 역사 증거 체계가 과거 커밋 SHA와 연결되어 있어, 제거 시 [REFACTORING-RETIRED-DOCUMENTS.json](../spec-driven/REFACTORING-RETIRED-DOCUMENTS.json) 퇴역 등록이 필요합니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (현행 유지 — 권장)** | `plugins/knowledge-manager`(v2 정렬 완료)와 `operational-preparation` 역사 증거 그대로 보존 | 0일 | 감사 이력 100% 보존, 원장 무결성 무변경 | 저장소 워킹트리 `460 MB`·13,808파일 유지 |
| **옵션 B (`operational-preparation` 퇴역·분리)** | 별도 아카이브 태그/브랜치에 동결 후 `main` 트리에서 제거하고 퇴역 색인에 등록 (`plugins/knowledge-manager`는 유지) | 1~2일 | 워킹트리 `460 MB` / 13,808파일 즉시 절감, 자체 `cks build` 경고 0건, git 검색 속도 향상 | 과거 평가 파일 열람 시 아카이브 커밋(`git show`) 필요 |

#### 권장 결정
- **권장**: 감사 편의성을 중시하면 **옵션 A (보류 유지)**, 개발자 클론·워킹트리 경량화가 우선이면 **옵션 B**를 별도 정리 PR로 승인 실행합니다.

---

### 3.8 `RR-E3` (`N-16`, `D-3`): `make refactoring-check` 18건 중 1건(`N-16`) 보류

#### 원장 원문 사실 (`main@05715b58`)
- **출처**: [docs/spec-driven/REFACTORING-PROGRESS.json](../spec-driven/REFACTORING-PROGRESS.json), [docs/spec-driven/REFACTORING-EXECUTION-SPEC.md](../spec-driven/REFACTORING-EXECUTION-SPEC.md), [docs/spec-driven/REFACTORING-REMAINING-WORKLIST.md](../spec-driven/REFACTORING-REMAINING-WORKLIST.md)
- **항목명**: **`N-16: 공개키·신뢰·권한` (운영 권한·고지)** — 상태: `waiting` (보류·미충족)
- **기술 준비 완료분 (`de15015a`)**: 패키지 바이트 인벤토리 결합 완료(35개 모듈, 4개 vendored asset, 포함 범위 내 누락 고지 **0건**).
- **미충족 사유 (`2026-10-10` ~ `2026-10-12` 사용자 결정)**:
  - 로컬 소스 빌드 및 commit/binary SHA 신뢰 방식을 선택해 서명 공개키 fingerprint 조건을 의도적으로 미충족 상태로 보류함(`user_decision_2026_10_12`: `waiting` 유지, 공개 배포 가능으로 표시하지 않음).
- **결론**: `N-16`은 코드 결함이 아니라 **로컬 개인 빌드 신뢰 vs 공식 Ed25519 공개키 서명 외부 배포**에 관한 릴리스 거버넌스 결정 항목입니다. 서명 검증 구현([cmd/cks/packagecli/verify.go](../../cmd/cks/packagecli/verify.go)) 자체는 Wave 5.9(`RR-C7`)에서 **96.0% 테스트 커버리지**로 검증을 마쳤습니다.

#### 선택지 비교

| 선택지 | 내용 | 공수 | 장점 | 단점 / 리스크 |
|---|---|---:|---|---|
| **옵션 A (보류 유지 — 로컬 운영 계속, 권장)** | `N-16`을 `waiting`으로 유지하고 로컬 소스 빌드 + commit/SHA 검증 방식으로 계속 운영 | 0일 | 서명 키 보관·교체·폐기 운영 부담 0 | `make refactoring-check`가 계속 `17/18 complete (1 remaining: N-16)`로 표시됨 |
| **옵션 B (공개 배포 전환 및 `N-16` 완료)** | 실제 오프라인 Ed25519 릴리스 키 발급, 공개키 fingerprint·권한자·보관/교체/폐기 정책·고지 범위 확정 후 `N-16` 증거 매니페스트 결합 (개인키 저장소 저장 금지) | 정책 결정 + 반나절 | `18/18 complete`, 외부 서명 바이너리 릴리스 가능 | 키 수명주기(분실/유출 시 폐기·교체) 운영 책임 발생 |

#### 권장 결정
- **권장**: 로컬·사내 소스 빌드 중심이라면 **옵션 A (보류 유지)**를 유지하고, 서명된 바이너리를 외부 공개 배포하기로 결정하는 시점에만 **옵션 B**를 실행합니다.

---

## 4. 의사결정 체크리스트

1. **아키텍처 통합 (`RR-C1`, `RR-C2`)**: 현행 유지(보류) / 전용 Wave 6 착수
2. **저장소·UI 위생 (`RR-C11`, `RR-C12`, `RR-E2`)**:
   - `RR-C11` (`scripts/` 563개): 보류 / 옵션 B 경량 격리
   - `RR-C12` (Viewer): 보류 / 옵션 B(`Atlas.tsx` `fetch` 2곳만 `api.ts` 이관) / 옵션 A(`GraphCanvas.tsx` 전면 분할)
   - `RR-E2` (`operational-preparation` 460 MB): 보존 유지 / 아카이브 분리
3. **실 LSP 서버 검증 (`RR-D7`)**: 보류 유지 / 로컬 `clangd`만 우선 실측(옵션 B) / Docker 4대 서버 매트릭스(옵션 A)
4. **기존 보류 (`RR-E1` Tree-sitter, `RR-E3` `N-16` 공개키 서명 배포)**: 현 보류 유지 확정 여부
