# Knowledge System Dashboard (tools/viewer)

Next.js 16 + TypeScript + `react-force-graph-{2d,3d}` 기반 코드 지식 그래프 viewer.
`output: 'export'`로 만들어진 정적 자산이 `pkg/viewerapi/web_assets`를 통해 `cks` / `cks-viewer` Go 바이너리에 `go:embed`로 박혀,
`cks viewer` (또는 단독 바이너리 `cks-viewer`)가 `:8080`에서 대시보드와 `/api/*`를 함께 serve한다.

> **첫 방문 시 이 문서부터 읽어라.** dev/prod 경로가 헷갈리기 쉽고,
> `next.config.mjs`의 `trailingSlash`가 dev에서 backend와 충돌하므로
> 무작정 `npm run dev`로 띄우면 막힌다.

---

## 1. 정상 경로 (Prod) — 가장 흔한 사용

`cd tools/viewer && npm run build`는 이 앱을 정적 export(out 디렉토리)해
`pkg/viewerapi/web_assets`로 복사할 수 있으며, 이어지는 `make build-bins`가
그 결과를 **cks / cks-viewer 바이너리**에 embed한다. 생성된 app이 없으면 대시보드는 미빌드 안내 페이지다.

```bash
# 0. 한 번만: 엔진 및 viewer 바이너리 빌드
make build-bins
# → ./bin/ckg ./bin/ckv ./bin/cks ./bin/cks-viewer

# 1. 분석 대상 프로젝트의 v2 DB 생성
./bin/cks build --mode=ckg --src=/path/to/project --db=/path/to/graph_v2.db
# → /path/to/graph_v2.db

# 2. 대시보드 열기 (in-process ReadOnly SQLite viewer API 포함)
./bin/cks viewer --db=/path/to/graph_v2.db --open
# → http://127.0.0.1:8080 자동 오픈 (또는 ./bin/cks-viewer --db=/path/to/graph_v2.db --open)
```

> **viewer를 수정했다면 `npm run build` 결과를 `pkg/viewerapi/web_assets`에 반영한 뒤 `make build-bins` 다시 실행.**
> embed된 대시보드는 컴파일 시점에 고정된다. 개발 루프에서는
> `CKS_DEV_VIEWER_DIR` (또는 `--static-dir`)로 디스크 오버레이를 쓰면 재빌드 없이 리로드된다.

### 토큰으로 보호하기 (선택)

같은 컴퓨터를 다른 사용자와 함께 쓴다면 토큰 파일을 지정한다. 파일이 없으면 권한 `0600`으로 새로 만든다.

```bash
./bin/cks viewer --db=/path/to/graph_v2.db --auth-token-file=/path/to/viewer.token --open
```

- **브라우저**: 로그인 창에서 사용자 이름은 아무 값이나 넣고, 비밀번호에 토큰 파일의 내용을 붙여 넣는다. 브라우저가 로그인 정보를 기억하며, 뷰어에는 로그아웃 기능이 없다.
- **다 쓴 뒤**: 브라우저를 완전히 종료하고 토큰 파일을 지운다. 다음에 실행하면 새 토큰이 만들어진다. 뷰어를 끈 뒤 다른 사용자가 같은 포트를 차지하면, 브라우저가 기억한 토큰을 그쪽으로 보낼 수 있기 때문이다. 같은 이유로 주소는 `localhost`가 아니라 `127.0.0.1`로 연다.
- **명령줄 클라이언트**: `Authorization: Bearer <토큰>` 헤더를 보낸다.
- **주소에 토큰을 넣지 않는다.** `http://user:token@host` 형식으로 열면 브라우저가 데이터 요청을 거부해 빈 화면이 나오고, 토큰이 방문 기록에 남을 수 있다.
- **`--api-url`과 함께 쓸 때**: 토큰은 이 뷰어만 보호하고 뒤쪽 서버로 전달되지 않는다. 뒤쪽 서버도 인증을 요구하면 데이터 요청이 `502`(`proxy_upstream_auth`)로 실패한다. 이때는 앞쪽 뷰어의 토큰을 끄고 뒤쪽 서버의 토큰으로 로그인한다.
- **개발할 때**: 브라우저는 로그인 정보를 다른 페이지가 보낸 요청에도 자동으로 붙인다. 지금 뷰어 API는 모두 조회용이다. 상태를 바꾸는 API를 추가하려면 이 로그인 방식을 먼저 다시 검토한다.

---

## 2. Dev — viewer만 빠르게 반복 (권장)

`CKS_DEV_VIEWER_DIR` 환경변수가 set되면, cks는 embed된 대시보드 대신
그 디렉토리의 정적 파일을 serve. 즉 **`ckg` 바이너리 재컴파일 없이도**
viewer 변경분을 확인할 수 있다.

```bash
# 한 번만
cd tools/viewer && npm ci --no-audit --no-fund

# 매 수정 사이클
cd tools/viewer && npm run build       # 약 3~5s
CKS_DEV_VIEWER_DIR=$(pwd)/tools/viewer/out \
  ./bin/cks viewer --graph=/path/to/graph-out --open
```

`trailingSlash` 충돌 없음 (Next dev 서버를 거치지 않으므로). 풀 hot reload는
아니지만 `npm run build`가 충분히 빨라 실용적.

---

## 3. Dev — Next hot reload (실험적, 비권장)

Next dev 서버의 hot reload를 쓰고 싶을 때. `npm run dev`로 :3001을 띄우고,
`/api/*`는 `:8080`의 `cks viewer`로 proxy.

```bash
# Term 1
./bin/cks viewer --db=/path/to/graph_v2.db --port=8080

# Term 2
cd tools/viewer && npm run dev   # :3001
```

**알려진 함정**:

- `next.config.mjs`의 `trailingSlash: true`는 정적 export 요구 사항(디렉토리
  구조 `/foo/index.html`을 만들기 위함)이지만, dev 서버에서 `/api/*` rewrite와
  충돌해 `:8080`의 Go backend가 404를 반환(`/api/manifest/` → 404,
  `/api/manifest` → 200). NODE_ENV 분기로 dev에서 끄는 시도도 redirect loop가
  남아 미해결.
- 위 문제 풀기 전엔 §2의 `CKS_DEV_VIEWER_DIR` 경로를 권장.

---

## 4. 데이터 모드 자동 감지

`src/lib/api.ts`의 `connectBackend()`가 manifest를 아래 순서로 요청해 판별한다. 처음 성공한 응답이 그대로 화면에 쓰인다.

| 순서 | 요청 | 성공하면 |
|---|---|---|
| 1 | `/api/v2/manifest` | `API` — `/api/*` REST 호출 |
| 2 | `./manifest.json` | `StaticAPI` — 정적 JSON 파일(`nodes/`, `edges/` 등)을 fetch |

- **`cks viewer`** → 1번이 성공한다.
- **static hosting** → 1번이 404이고, 정적 dir 루트에 둔 `manifest.json`이 응답한다.

즉 viewer 코드는 두 모드를 모두 지원하지만, 각 모드는 데이터를 다르게 fetch한다.

---

## 5. 디렉토리 구조

| 경로 | 역할 |
|---|---|
| `app/{page,layout}.tsx`, `app/globals.css` | Next App Router 엔트리, 전역 CSS. 화면 색과 글꼴, 글자 크기는 `globals.css` 맨 위의 변수에만 있다 |
| `src/components/App.tsx` | 부팅·네비게이션·키보드 단축키·패널 레이아웃 |
| `src/components/GraphCanvas.tsx` | 2D/3D 그래프 본체. react-force-graph 래핑 |
| `src/components/focus/` | 선택한 노드와 이웃을 보여 주는 화면. 지도를 덮고, 방향키로 이웃 노드로 이동한다 |
| `src/components/{NodeDetail,NodeList,TopBar,…}.tsx` | UI 패널들 |
| `src/store/store.ts` | zustand 전역 상태 (visibleIds, walk, anchorId, history…) |
| `src/lib/api.ts` | `IAPI`, `API`, `StaticAPI`, `connectBackend` |
| `src/lib/{theme,useTheme}.ts` | 데이터 색(노드·엣지·언어·클러스터)과 테마 선택 |
| `src/lib/{textSize,useTextSize}.ts` | 글자 크기 선택과, 캔버스가 쓰는 글꼴과 크기 |
| `src/lib/{edges,encoding,depth}.ts` | 엣지 그룹·노드 표현·초기 로딩 |
| `src/lib/{focusGraph,focusLabels,focusLayout,walk}.ts` | 선택 화면의 이웃·이름·배치·이동 규칙 (순수 함수, `tests/focus-layout.spec.js`) |
| `out/` (`.gitignore`) | `npm run build` 결과. 정적 자산을 `pkg/viewerapi/web_assets`로 복사해 embed |

---

## 6. 빌드 / 검증 스크립트

```bash
cd tools/viewer
npm run typecheck     # tsc --noEmit
npm run lint          # eslint + CSS 의 색·글자 검사 (scripts/check-css.mjs)
npm run build         # 정적 export → out/
npm run test:smoke    # Playwright 스모크
```

production 통합 검증:

```bash
make build-bins
./bin/cks viewer --db=/some/graph_v2.db --open
```

---

## 7. 흔한 함정 체크리스트

| 증상 | 원인 | 해결 |
|---|---|---|
| viewer를 고쳤는데 화면이 그대로 | embed된 viewer는 컴파일 시점에 고정 | `pkg/viewerapi/web_assets` 갱신 후 `make build-bins` 다시 / 또는 §2 `CKS_DEV_VIEWER_DIR` |
| `npm run dev`에서 `/api/* → 500` | backend(cks viewer) 안 떠 있음 또는 trailingSlash 충돌 | §2 경로로 전환 권장 |
| `cks viewer` 후 빈 캔버스 | `--db` 경로에 v2 SQLite DB 없음 | `cks build`부터 |
| "1 Issue" 좌하단 빨간 배지 | `/api/*` 호출 실패 (manifest/edges/nodes 중 하나) | 콘솔 / 서버 로그 확인 |
| `ERR_TOO_MANY_REDIRECTS` on `/api/*` | Next dev + trailingSlash 처리 충돌 | §2로 전환 |
| `THREE.WARNING: Multiple instances` | `react-force-graph-3d`가 자체 three.js 번들. 무시 가능 | — |

---

## 8. 시각 효과 구현 위치

다음 효과의 구현 위치를 기준으로 동작을 확인한다:

| 효과 | 위치 | 키 변수 |
|---|---|---|
| 다크 테마의 보라/네이비 배경 | `app/globals.css` | `--map-glow` |
| 마지막 선택 노드의 링 | `src/components/graph/selectionMark.ts` | `drawMark` (2D), `createMark`와 `paintMark` (3D), 색은 `--ring` |
| 선택 화면 이동 슬라이드 (220ms) | `src/components/focus/FocusView.module.css` | `from-right`, `from-left` |
| Edge gradient (src 불투명 → dst 투명) | `GraphCanvas.tsx linkCanvasObject` 2D | `linkCanvasObjectMode='after'`, alpha 0.85→0 |

### 테마

메뉴 오른쪽 끝에서 System, Light, Dark를 고른다. 선택은 `localStorage`의 `ckg.theme`에 남고, `<html data-theme>`이 결과를 담는다.
`src/lib/theme.ts`의 `THEME_SCRIPT`가 첫 화면을 그리기 전에 이 값을 정한다. 서버는 이 스크립트의 해시를 CSP에 넣는다.

- 컴포넌트와 CSS 모듈에는 색을 직접 쓰지 않는다. `npm run lint`가 막는다.
- 버튼, 글자, 배경의 색은 `app/globals.css` 맨 위에 두 테마로 정의한 변수를 쓴다.
- 데이터 색은 `src/lib/theme.ts`에 두 테마 값으로 둔다. HTML과 SVG는 `domColor`를 쓰고, 캔버스는 `useTheme`의 값을 쓴다.
- 캔버스는 테마가 바뀌어도 다시 만들지 않는다. 배치, 카메라, 선택한 노드가 그대로 남아야 한다.
- 데이터 색은 CSS `light-dark()`를 쓴다. Chrome 123, Firefox 120, Safari 17.5부터 지원한다.
- `tests/theme.spec.js`가 두 테마에서 모든 글자의 대비가 4.5:1 이상인지 확인한다.

### 글자와 배치

메뉴의 Text size에서 S, M, L을 고른다. 선택은 `localStorage`의 `ckg.fontSize`에 남고, 모든 페이지에 적용된다.
`src/lib/textSize.ts`의 `TEXT_SIZE_SCRIPT`가 첫 화면을 그리기 전에 `<html data-text-size>`에 값을 넣는다.

- 글꼴은 `--font-ui`와 `--font-code` 두 가지다. 뒤의 것은 코드, 경로, ID, 시그니처에만 쓴다.
- 크기는 `--fs-title`, `--fs-name`, `--fs-body`, `--fs-small`, `--fs-min`만 쓴다. 11px보다 작은 글자는 없다. 직접 쓴 글꼴과 크기는 `npm run lint`가 막는다.
- 캔버스와 SVG는 `useCanvasText`로 같은 값을 읽는다.
- 누르는 것은 가로와 세로가 24px 이상이다. 체크박스는 라벨과 함께 센다.
- 위아래 막대의 높이는 글자 크기와 상관없이 같다. 높이가 달라지면 지도 크기가 바뀌고 카메라가 움직인다.
- 선택 화면에 이름을 놓을 폭이 모자라면 범례는 그림 옆이 아니라 그림 위에 놓인다. 이름은 줄이지 않는다.
- `tests/layout.spec.js`가 다섯 화면을 세 가지 창 크기와 S, M, L에서 확인한다.

BFS-ripple은 기존 문서의 선택적 UI 제안이며 필수 잔여로 승인된 기능이 아니다. 채택 시 cooldown 후 redraw와 성능·접근성 기준을 정해 [별도 후속 범위](../../docs/REMAINING-WORK.md)로 진행한다.

---

## 9. 다음에 헷갈리지 않으려면

- "viewer 안 켜져요" → §1 또는 §2.
- "viewer 수정했는데 안 보여요" → §1 또는 §2의 `CKS_DEV_VIEWER_DIR`. 절대 §3 먼저 시도하지 말 것.
- "데이터가 안 보여요" → `cks build`로 `graph_v2.db`가 진짜 생겼는지 + `--db` 경로가 맞는지부터.
- "정적 fallback/개발 오버레이" → `CKS_DEV_VIEWER_DIR=tools/viewer/out` 또는 `--static-dir`.

The frontend workspace has its own `go.mod` boundary so root Go checks do not
traverse Go samples inside npm dependencies. Run its build and checks with npm;
the root module continues to test and lint all maintained Go packages.
