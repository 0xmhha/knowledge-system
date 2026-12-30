'use client';

// Atlas — vector/web/viewer/index.html (734줄 vanilla-JS "ckv Atlas") 의
// React 포팅. 핵심 규율: 프레임 단위 캔버스 렌더링/인터랙션은 원본 그대로
// 명령형(imperative)으로 useEffect 안에 두고, DOM querySelector 접근만
// React ref 로, 컨트롤 위젯만 React state 로 바꾼다. 렌더 루프의 클로저가
// 최신 값을 보도록 가변 상태는 단일 stateRef 객체에 담아 공유한다.
//
// 백엔드 계약(vector/web/viewer/serve.py)과 동일한 경로로 fetch 한다:
//   GET /data/points.json  · GET /config  · GET /query?q=&k=&lang=
// (Next 정적 export 이므로 서버 코드 없음 — next.config rewrite 가
//  이 경로들을 Python 백엔드로 프록시한다. 라우팅/프록시는 별도 처리.)

import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import {
  API,
  type VectorAtlasAxisDTO,
  type VectorAtlasMetaTuple,
  type VectorSearchHitDTO,
  type VectorSearchResultDTO,
} from '@/lib/api';
import { clipLabel, fileReference, shortSymbolName } from '@/lib/symbolLabel';
import { categoryColor, clusterColor, domColor, mix, withAlpha, type ThemedColor } from '@/lib/theme';
import { useCanvasText, type CanvasText } from '@/lib/useTextSize';
import { useTheme, type CanvasTheme } from '@/lib/useTheme';
import styles from './Atlas.module.css';

// ---- 데이터 형상 (serve.py + index.html 사용처와 일치) ----
// meta 튜플: [chunk_id, sym, file, category, lang, kind, line, isTest, cluster]
type Meta = VectorAtlasMetaTuple;
type Axis = VectorAtlasAxisDTO;

interface Config {
  dim?: number;
  evr?: number[];
  db: string;
  model: string;
  projection: boolean;
  axes?: Axis[] | null;
}

type Hit = VectorSearchHitDTO;
type QueryResult = VectorSearchResultDTO;

const atlasApi = new API();

type ViewMode = 'space' | 'score' | 'matrix';

// hits Map 값: 화면 렌더용으로 정규화 점수·순위·원본 hit 을 함께 보관.
interface HitEntry { score: number; rank: number; h: Hit; }
// score 뷰 히트 지오메트리 (hover 판정용)
interface SGeo { x: number; y: number; r: number; idx: number; cid: string; }
// matrix 뷰 지오메트리 (hover 판정용)
interface MGeo { ox: number; oy: number; cell: number; K: number; }
// 캔버스에서 라벨이나 원이 차지하는 영역 (겹침 판정용)
interface Box { left: number; right: number; top: number; bottom: number; }
// 이름을 붙일 히트의 원.
interface HitMark { x: number; y: number; r: number; rank: number; name: string; score: string; }

// 렌더 루프가 읽는 전체 가변 상태 — 명령형 클로저가 항상 최신 값을 보도록
// 단일 ref 에 모은다.
interface RenderState {
  theme: CanvasTheme;
  text: CanvasText;
  N: number;
  XYZ: Float32Array | null;
  META: Meta[];
  byChunk: Map<string, number>;
  CLUSTER_LABELS: string[];
  AXES: Axis[] | null;
  PBUF: Float32Array | null;   // 전 점 투영 버퍼 (draw ↔ pick 공유)
  ORD: number[] | null;        // 깊이 정렬 순서
  VMODE: ViewMode;
  QRES: QueryResult | null;
  SGEO: SGeo[];
  MGEO: MGeo | null;
  yaw: number; pitch: number; dist: number;
  colorBy: number; psize: number; labelMode: string; dimBg: boolean;
  hits: Map<string, HitEntry>;
  queryXYZ: [number, number, number] | null;
  curQuery: string;
  hoverIdx: number; selIdx: number; selChunk: string | null;
  rotTimer: number | null;
  seq: number;
  DPR: number;
  k: string; lang: string;
}

// ---- 카메라 초기값 ----
const CAM0 = { yaw: 0.6, pitch: 0.35, dist: 2.6 };

const HINTS: Record<ViewMode, string> = {
  space: '드래그=회전 · 휠=줌 · 클릭=선택',
  score: '가로축 = 종합 점수 · 원 안 숫자 = 검색 순위',
  matrix: '셀(i,j) = i위·j위 히트 간 코사인 유사도 — 진하면 중복, 옅으면 다양',
};

// 검색 순위를 정한 방법 (응답 metadata.mode)
const SEARCH_MODES: Record<string, string> = {
  hybrid: '벡터 검색 + 단어 검색',
  fts: '단어 검색',
};

// 결과 목록의 순서와 점수가 무엇인지 알리는 문구
const SCORE_NOTES: Record<string, string> = {
  hybrid: '검색 순위 순서입니다. 종합 점수는 순위 점수와 코사인 유사도를 섞은 값이라 순서와 다를 수 있습니다.',
  fts: '검색 순위 순서입니다. 종합 점수는 1위를 1로 환산한 순위 점수입니다.',
};

const CANVAS_LABEL_MAX = 24;
// 채운 원과 이름으로 강조하는 상위 히트의 수.
const TOP_HITS = 5;
const QUERY_SIZE = 9;
// 라벨 설정마다 이름을 붙이는 히트의 수.
const NAMED_HITS: Record<string, number> = { none: 0, hits: TOP_HITS, hits10: 10 };
// 라벨 바탕의 불투명도. 뒤의 점이 비쳐 보여도 글자는 읽힌다.
const LABEL_ALPHA = .94;
const LABEL_PADDING = 6;
// 캔버스 가장자리와 라벨 사이의 간격.
const LABEL_MARGIN = 6;
// 글자 크기에 대한 비율: 라벨의 높이, 그리고 원의 중심에서 숫자의 밑줄까지.
const LABEL_LINE = 4 / 3;
const DIGIT_DROP = .35;

function createTipElement<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  text?: string,
  color?: string,
): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  if (text !== undefined) el.textContent = text;
  if (color !== undefined) el.style.color = color;
  return el;
}

// 색 기준(colorBy)이 cluster 가 아닐 때 점이 속하는 범례 항목.
function legendValue(m: Meta, colorBy: number): string {
  if (colorBy === 7) return m[7] === 1 ? 'test' : 'production';
  return String(m[colorBy] || '');
}

function pointColor(m: Meta, colorBy: number): ThemedColor {
  return colorBy === 8 ? clusterColor(m[8]) : categoryColor(legendValue(m, colorBy));
}

// 유사도 히트맵 색. 유사도가 0.3 이하이면 바탕색이고 1 에 가까울수록 진하다.
function simColor(v: number, { ui }: CanvasTheme): string {
  return mix(ui.panel, ui.hl, Math.max(0, Math.min(1, (v - 0.3) / 0.7)));
}

// 축 끝 라벨은 양 끝 점의 이름을 쉼표로 이은 값이다. 첫 이름만 짧게 쓴다.
function poleLabel(s: string | undefined): string { return canvasLabel((s || '').split(',')[0].trim()); }

function canvasLabel(name: string): string { return clipLabel(shortSymbolName(name), CANVAS_LABEL_MAX); }

function hitName(h: Hit): string { return h.symbol || h.citation.file.split('/').pop() || ''; }

function hitReference(h: Hit): string {
  return fileReference(h.citation.file, h.citation.start_line, h.citation.end_line);
}

// 라벨을 box 의 위아래에서 가장 가까운 빈 자리에 놓는다. 거리가 같으면 위에 놓는다.
// 빈 자리가 없으면 null 이다. 겹쳐 그리면 둘 다 읽을 수 없다.
function placeLabel(box: Box, taken: Box[], canvasHeight: number): Box | null {
  const height = box.bottom - box.top;
  const blockers = taken.filter((o) => box.left < o.right && box.right > o.left);
  const isFree = ({ top, bottom }: Box) => top >= 0 && bottom <= canvasHeight
    && !blockers.some((o) => top < o.bottom && bottom > o.top);
  const below = (top: number): Box => ({ ...box, top, bottom: top + height });
  const above = (bottom: number): Box => ({ ...box, top: bottom - height, bottom });
  const distance = (b: Box) => Math.abs(b.top - box.top);
  // 가장 가까운 빈 자리는 제자리이거나, 가로막는 것 또는 캔버스 가장자리에 맞닿은 자리다.
  const places = [
    box, above(canvasHeight), below(0),
    ...blockers.map((o) => above(o.top)), ...blockers.map((o) => below(o.bottom)),
  ];
  return places
    .filter((b) => isFree(b) && distance(b) < canvasHeight)
    .sort((a, b) => distance(a) - distance(b) || a.top - b.top)[0] ?? null;
}

const around = (x: number, y: number, r: number): Box => ({ left: x - r, right: x + r, top: y - r, bottom: y + r });

const LEGEND_NAMES: Record<number, string> = { 3: 'category', 4: 'language', 5: 'kind', 7: 'test', 8: 'cluster' };

export default function Atlas() {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const centerRef = useRef<HTMLDivElement | null>(null);
  const tipRef = useRef<HTMLDivElement | null>(null);
  const drawRef = useRef<(() => void) | null>(null);
  const timerRef = useRef<number | null>(null);

  const theme = useTheme();
  const text = useCanvasText();
  const stateRef = useRef<RenderState>({
    theme, text,
    N: 0, XYZ: null, META: [], byChunk: new Map(), CLUSTER_LABELS: [], AXES: null,
    PBUF: null, ORD: null, VMODE: 'space', QRES: null, SGEO: [], MGEO: null,
    yaw: CAM0.yaw, pitch: CAM0.pitch, dist: CAM0.dist,
    colorBy: 8, psize: 2.5, labelMode: 'hits', dimBg: true,
    hits: new Map(), queryXYZ: null, curQuery: '',
    hoverIdx: -1, selIdx: -1, selChunk: null,
    rotTimer: null, seq: 0, DPR: 1, k: '20', lang: '',
  });
  useEffect(() => {
    Object.assign(stateRef.current, { theme, text });
    drawRef.current?.();
  }, [theme, text]);

  // ---- 컨트롤 위젯 state (JSX 재렌더용; draw 는 stateRef 를 읽는다) ----
  const [vmode, setVmode] = useState<ViewMode>('space');
  const [colorBy, setColorBy] = useState(8);
  const [psize, setPsize] = useState(2.5);
  const [labelMode, setLabelMode] = useState('hits');
  const [dimBg, setDimBg] = useState(true);
  const [autoRot, setAutoRot] = useState(false);
  const [kValue, setKValue] = useState('20');
  const [langValue, setLangValue] = useState('');
  const [query, setQuery] = useState('');

  const [dataLoaded, setDataLoaded] = useState(false);
  const [statusNode, setStatusNode] = useState<ReactNode>('데이터 로딩중…');
  const [config, setConfig] = useState<Config | null>(null);
  const [languages, setLanguages] = useState<string[]>([]);
  const [detailNode, setDetailNode] = useState<ReactNode>(null);
  // undefined = 초기(검색 전) · null = 검색어 비움 · QueryResult = 결과
  const [panelData, setPanelData] = useState<QueryResult | null | undefined>(undefined);
  const [hoverHit, setHoverHit] = useState<string | null>(null);
  const [cvLegendVisible, setCvLegendVisible] = useState(false);
  // 설명 상자가 나타나거나 내용이 바뀌면 그 상자를 피해 라벨을 다시 놓는다.
  useEffect(() => { drawRef.current?.(); }, [cvLegendVisible, panelData, vmode]);

  // ---- 검색: 타이핑 → 디바운스 → /api/v2/vector/search ----
  const runSearch = useCallback(async (q: string) => {
    const st = stateRef.current;
    const my = ++st.seq;
    setStatusNode(<>검색중… &quot;<b>{q}</b>&quot;</>);
    try {
      const d: QueryResult = await atlasApi.vectorSearch(q, st.k, st.lang);
      if (my !== st.seq) return;
      if (d.error) {
        setStatusNode(<span className={styles.err}>에러: {d.error}</span>);
        return;
      }
      st.hits = new Map();
      (d.hits || []).forEach((h, idx) => st.hits.set(h.chunk_id, { score: h.score.normalized, rank: idx + 1, h }));
      st.queryXYZ = d.query_xyz || null;
      st.curQuery = q;
      st.selChunk = null;
      st.QRES = d;
      setCvLegendVisible(st.VMODE === 'space');
      setPanelData(d);
      drawRef.current?.();
      const inCloud = [...st.hits.keys()].filter((c) => st.byChunk.has(c)).length;
      const mode = SEARCH_MODES[d.metadata?.mode ?? ''];
      setStatusNode(
        <>
          &quot;<b>{q}</b>&quot; → <b>{st.hits.size}</b> hits (공간 표시 {inCloud}){mode ? ` · ${mode}` : ''}
        </>,
      );
    } catch (e) {
      if (my === stateRef.current.seq) {
        setStatusNode(<span className={styles.err}>요청 실패: {String(e)}</span>);
      }
    }
  }, []);

  const onQueryInput = useCallback((val: string) => {
    setQuery(val);
    const st = stateRef.current;
    if (timerRef.current != null) clearTimeout(timerRef.current);
    const q = val.trim();
    if (!q) {
      st.hits = new Map();
      st.queryXYZ = null;
      st.curQuery = '';
      st.selChunk = null;
      st.QRES = null;
      setCvLegendVisible(false);
      setPanelData(null);
      drawRef.current?.();
      setStatusNode(<>{st.N} chunks — 대기중</>);
      return;
    }
    timerRef.current = window.setTimeout(() => runSearch(q), 350);
  }, [runSearch]);

  // 결과 수나 언어를 바꾸면 현재 질의를 바로 다시 검색한다.
  const rerunSearch = () => {
    if (timerRef.current != null) clearTimeout(timerRef.current);
    const q = query.trim();
    if (q) runSearch(q);
  };

  // ---- 명령형 캔버스 렌더링/인터랙션 (원본 index.html 을 그대로 포팅) ----
  useEffect(() => {
    const canvas = canvasRef.current;
    const center = centerRef.current;
    if (!canvas || !center) return;
    const ctx = canvas.getContext('2d');
    if (!ctx) return;

    const st = stateRef.current;
    st.DPR = window.devicePixelRatio || 1;

    const getWH = (): [number, number] => {
      const r = center.getBoundingClientRect();
      return [r.width, r.height];
    };

    function setFont(size: 'body' | 'small' | 'min', weight: 'normal' | 'bold' = 'normal') {
      ctx!.font = `${weight} ${st.text[size]}px ${st.text.ui}`;
    }

    // ---- 3D → 2D ----
    function rot(x: number, y: number, z: number): [number, number, number] {
      const { yaw, pitch } = st;
      const cy = Math.cos(yaw), sy = Math.sin(yaw), cp = Math.cos(pitch), sp = Math.sin(pitch);
      const x1 = cy * x + sy * z, z1 = -sy * x + cy * z;
      const y2 = cp * y - sp * z1, z2 = sp * y + cp * z1;
      return [x1, y2, z2];
    }
    function projPt(x: number, y: number, z: number, W: number, H: number): [number, number, number] | null {
      const [rx, ry, rz] = rot(x, y, z);
      const zc = rz + st.dist;
      if (zc <= 0.05) return null;
      const f = (Math.min(W, H) * 0.85) / zc;
      return [W / 2 + rx * f, H / 2 - ry * f, zc];
    }
    function line3(ax: number, ay: number, az: number, bx: number, by: number, bz: number,
      W: number, H: number, color: string, width: number) {
      const p1 = projPt(ax, ay, az, W, H), p2 = projPt(bx, by, bz, W, H);
      if (!p1 || !p2) return;
      ctx!.strokeStyle = color; ctx!.lineWidth = width;
      ctx!.beginPath(); ctx!.moveTo(p1[0], p1[1]); ctx!.lineTo(p2[0], p2[1]); ctx!.stroke();
    }

    // 기준면: 바닥 그리드(y=−1) + 경계 큐브 (단안 깊이 단서).
    function drawCubeGrid(W: number, H: number) {
      const { ui } = st.theme;
      for (let g = -1; g <= 1.001; g += 0.5) {
        line3(g, -1, -1, g, -1, 1, W, H, ui.raised, 1);
        line3(-1, -1, g, 1, -1, g, W, H, ui.raised, 1);
      }
      const E = [[-1, -1, -1, 1, -1, -1], [1, -1, -1, 1, -1, 1], [1, -1, 1, -1, -1, 1], [-1, -1, 1, -1, -1, -1],
        [-1, 1, -1, 1, 1, -1], [1, 1, -1, 1, 1, 1], [1, 1, 1, -1, 1, 1], [-1, 1, 1, -1, 1, -1],
        [-1, -1, -1, -1, 1, -1], [1, -1, -1, 1, 1, -1], [1, -1, 1, 1, 1, 1], [-1, -1, 1, -1, 1, 1]];
      for (const e of E) line3(e[0], e[1], e[2], e[3], e[4], e[5], W, H, ui.border, 1);
    }

    // 캔버스 위에 놓인 설명 상자들. 그 아래의 라벨은 보이지 않는다.
    function overlayBoxes(): Box[] {
      const base = center!.getBoundingClientRect();
      return [...center!.querySelectorAll('[data-overlay]')].map((el) => {
        const { left, right, top, bottom } = el.getBoundingClientRect();
        return { left: left - base.left, right: right - base.left, top: top - base.top, bottom: bottom - base.top };
      });
    }

    // 지금 글꼴로 쓴 글자를 담는 상자. x 는 가운데, bottom 은 아래쪽이다.
    function labelBox(text: string, x: number, bottom: number, size: 'small' | 'min', W: number): Box {
      const width = ctx!.measureText(text).width + 2 * LABEL_PADDING;
      const left = Math.max(LABEL_MARGIN, Math.min(W - width - LABEL_MARGIN, x - width / 2));
      return { left, right: left + width, top: bottom - Math.round(st.text[size] * LABEL_LINE), bottom };
    }

    function drawLabel(text: string, box: Box, color: string, border: string) {
      const height = box.bottom - box.top;
      ctx!.fillStyle = withAlpha(st.theme.ui.panel, LABEL_ALPHA); ctx!.strokeStyle = border; ctx!.lineWidth = 1;
      ctx!.beginPath();
      ctx!.roundRect(box.left, box.top, box.right - box.left, height, height / 2);
      ctx!.fill(); ctx!.stroke();
      ctx!.fillStyle = color; ctx!.textAlign = 'center';
      ctx!.fillText(text, (box.left + box.right) / 2, box.bottom - height / 4);
    }

    // (x, y) 에 있는 반지름 r 의 표시를 그 위나 아래에 놓인 라벨과 잇는다.
    function drawLeader(x: number, y: number, r: number, box: Box, color: string) {
      const isBelow = box.top > y;
      ctx!.strokeStyle = withAlpha(color, .45); ctx!.lineWidth = 1;
      ctx!.beginPath();
      ctx!.moveTo(x, isBelow ? y + r : y - r); ctx!.lineTo(x, isBelow ? box.top : box.bottom);
      ctx!.stroke();
    }

    // 히트 이름은 모든 원의 자리를 정한 뒤에 놓는다. 다른 것과 겹치면 옮기고 선으로 잇는다.
    // 순위가 높은 이름부터 놓으므로, 자리가 모자라면 낮은 순위의 이름이 빠진다.
    function drawHitLabels(marks: HitMark[], taken: Box[], W: number, H: number) {
      const { ui } = st.theme;
      setFont('small', 'bold');
      const labels = marks.flatMap(({ x, y, r, rank, name, score }) => {
        const text = `#${rank} ${canvasLabel(name)} · ${score}`;
        const box = placeLabel(labelBox(text, x, y - r - 2, 'small', W), taken, H);
        if (!box) return [];
        taken.push(box);
        drawLeader(x, y, r, box, ui.danger);
        return [{ text, box }];
      });
      for (const { text, box } of labels) drawLabel(text, box, ui.danger, ui.border);
    }

    function drawHit(x: number, y: number, r: number, rank: number, color: ReturnType<typeof hitColor>) {
      ctx!.beginPath(); ctx!.arc(x, y, r, 0, 7);
      ctx!.fillStyle = color.fill; ctx!.fill();
      ctx!.strokeStyle = color.edge; ctx!.lineWidth = 1.5; ctx!.stroke();
      setFont('min', 'bold');
      ctx!.fillStyle = color.text; ctx!.textAlign = 'center';
      ctx!.fillText(String(rank), x, y + st.text.min * DIGIT_DROP);
    }

    // 축의 방향, 이름, 색.
    function axesOf(ui: CanvasTheme['ui']): [[number, number, number], string, string][] {
      return [[[1, 0, 0], 'PC1', ui.danger], [[0, 1, 0], 'PC2', ui.ok], [[0, 0, 1], 'PC3', ui.accent]];
    }

    function drawAxes(W: number, H: number) {
      const { ui } = st.theme;
      for (const [d, , c] of axesOf(ui)) {
        const p0 = projPt(-d[0], -d[1], -d[2], W, H), p1 = projPt(d[0], d[1], d[2], W, H);
        const pm = projPt(0, 0, 0, W, H);
        if (!p0 || !p1 || !pm) continue;
        ctx!.strokeStyle = ui.border; ctx!.lineWidth = 1;
        ctx!.beginPath(); ctx!.moveTo(p0[0], p0[1]); ctx!.lineTo(pm[0], pm[1]); ctx!.stroke();
        ctx!.strokeStyle = c; ctx!.globalAlpha = .65; ctx!.lineWidth = 1.4;
        ctx!.beginPath(); ctx!.moveTo(pm[0], pm[1]); ctx!.lineTo(p1[0], p1[1]); ctx!.stroke();
        const vx = p1[0] - pm[0], vy = p1[1] - pm[1], L = Math.hypot(vx, vy) || 1;
        const ux = vx / L, uy = vy / L;
        ctx!.beginPath();
        ctx!.moveTo(p1[0], p1[1]);
        ctx!.lineTo(p1[0] - ux * 9 - uy * 4, p1[1] - uy * 9 + ux * 4);
        ctx!.lineTo(p1[0] - ux * 9 + uy * 4, p1[1] - uy * 9 - ux * 4);
        ctx!.closePath(); ctx!.fillStyle = c; ctx!.fill();
        ctx!.globalAlpha = 1;
      }
    }

    // 축 이름은 점 위에 그린다. 점이 가리면 읽을 수 없다.
    function drawAxisNames(taken: Box[], W: number, H: number) {
      const { ui } = st.theme;
      setFont('min', 'bold');
      axesOf(ui).forEach(([d, name, c], a) => {
        const ends: [string, string, number, string][] = [['+', st.AXES?.[a].pos ?? '', 1, c], ['−', st.AXES?.[a].neg ?? '', -1, ui.sub]];
        for (const [sign, pole, side, color] of ends) {
          const p = projPt(side * d[0], side * d[1], side * d[2], W, H);
          if (!p) continue;
          const text = [`${name}${sign}`, poleLabel(pole)].filter(Boolean).join(' · ');
          const box = placeLabel(labelBox(text, p[0], p[1] + (side > 0 ? -8 : 22), 'min', W), taken, H);
          if (!box) continue;
          taken.push(box);
          drawLabel(text, box, color, ui.border);
        }
      });
    }

    // 히트 원의 색: 상위 5 는 채운 원, 나머지는 테두리 원, 선택한 히트는 글자색 원.
    function hitColor(top5: boolean, selected: boolean): { fill: string; edge: string; text: string } {
      const { ui } = st.theme;
      if (selected) return { fill: ui.text, edge: ui.bg, text: ui.bg };
      if (top5) return { fill: ui.hl, edge: ui.bg, text: ui['on-accent'] };
      return { fill: ui['danger-bg'], edge: ui.hl, text: ui.danger };
    }

    // ---- 점수 축 뷰: beeswarm ----
    function drawScore(W: number, H: number) {
      const { ui } = st.theme;
      st.SGEO = [];
      const arr = st.QRES && st.QRES.hits ? st.QRES.hits : [];
      const x0 = 80, x1 = W - 50, yAxis = H - 90;
      const lowest = Math.min(...arr.map((h) => h.score.normalized));
      const smin = Math.max(0, Math.min(0.3, Math.floor(lowest * 10) / 10)), smax = 1.0;
      const X = (s: number) => x0 + (Math.max(smin, Math.min(smax, s)) - smin) / (smax - smin) * (x1 - x0);
      ctx!.strokeStyle = ui.border; ctx!.lineWidth = 1.5;
      ctx!.beginPath(); ctx!.moveTo(x0, yAxis); ctx!.lineTo(x1, yAxis); ctx!.stroke();
      setFont('min'); ctx!.textAlign = 'center';
      for (let s = smin; s <= smax + 1e-9; s += 0.1) {
        const x = X(s);
        ctx!.strokeStyle = ui.border; ctx!.beginPath(); ctx!.moveTo(x, yAxis); ctx!.lineTo(x, yAxis + 6); ctx!.stroke();
        ctx!.fillStyle = ui.sub; ctx!.fillText(s.toFixed(1), x, yAxis + 20);
      }
      ctx!.fillStyle = ui.text; setFont('small', 'bold');
      ctx!.fillText('종합 점수 →', (x0 + x1) / 2, yAxis + 42);
      if (!arr.length) {
        ctx!.fillStyle = ui.sub; setFont('body'); ctx!.textAlign = 'center';
        ctx!.fillText('검색하면 히트가 이 축 위에 배치됩니다', W / 2, H / 2);
        return;
      }
      const placed: { x: number; lane: number }[] = [];
      arr.forEach((h, idx) => {
        const x = X(h.score.normalized);
        let lane = 0;
        while (placed.some((p) => p.lane === lane && Math.abs(p.x - x) < 18)) lane++;
        placed.push({ x, lane });
        st.SGEO.push({ x, y: yAxis - 34 - lane * 36, r: idx < TOP_HITS ? 11 : 8, idx, cid: h.chunk_id });
      });
      const marks = st.SGEO.slice(0, TOP_HITS).map(({ x, y, r, idx }) => (
        { x, y, r, rank: idx + 1, name: hitName(arr[idx]), score: arr[idx].score.normalized.toFixed(3) }));
      const axis = { left: 0, right: W, top: yAxis, bottom: H };
      drawHitLabels(marks, [axis, ...overlayBoxes(), ...st.SGEO.map(({ x, y, r }) => around(x, y, r))], W, H);
      for (const { x, y, r: rr, idx } of st.SGEO) {
        ctx!.strokeStyle = withAlpha(ui.hl, .18); ctx!.lineWidth = 1;
        ctx!.beginPath(); ctx!.moveTo(x, y + rr); ctx!.lineTo(x, yAxis); ctx!.stroke();
        drawHit(x, y, rr, idx + 1, hitColor(idx < TOP_HITS, arr[idx].chunk_id === st.selChunk));
      }
    }

    // ---- 유사도 행렬 뷰 ----
    function drawMatrix(W: number, H: number) {
      const { ui } = st.theme;
      st.MGEO = null;
      const arr = st.QRES && st.QRES.hits ? st.QRES.hits : [];
      const S = st.QRES ? st.QRES.sim : null;
      if (!arr.length || !S) {
        ctx!.fillStyle = ui.sub; setFont('body'); ctx!.textAlign = 'center';
        ctx!.fillText('검색하면 히트 간 유사도 행렬이 표시됩니다', W / 2, H / 2);
        return;
      }
      const K = arr.length;
      const cell = Math.max(10, Math.min(32, Math.floor(Math.min(W - 200, H - 160) / K)));
      const ox = 120, oy = 70;
      setFont('min');
      for (let i = 0; i < K; i++) {
        if (cell >= 13 || i % 5 === 0) {
          ctx!.fillStyle = i < 5 ? ui.danger : ui.sub; ctx!.textAlign = 'center';
          ctx!.fillText(String(i + 1), ox + i * cell + cell / 2, oy - 6);
          ctx!.textAlign = 'right';
          ctx!.fillText(String(i + 1), ox - 6, oy + i * cell + cell / 2 + 3);
        }
        for (let j = 0; j < K; j++) {
          const v = S[i] && S[i][j] != null ? S[i][j] : null;
          ctx!.fillStyle = v == null ? ui.raised : simColor(v, st.theme);
          ctx!.fillRect(ox + j * cell, oy + i * cell, cell - 1, cell - 1);
        }
      }
      ctx!.fillStyle = ui.text; setFont('small', 'bold'); ctx!.textAlign = 'left';
      const title = '히트 간 코사인 유사도 — 붉을수록 서로 비슷(중복), 덜 붉을수록 다양';
      // 좁은 화면에서는 끝이 잘리지 않게 왼쪽으로 당긴다.
      ctx!.fillText(title, Math.max(6, Math.min(ox, W - ctx!.measureText(title).width - 6)), oy - 28);
      const lx = ox + K * cell + 24, ly = oy, lh = Math.min(160, K * cell);
      for (let t = 0; t <= 1; t += 0.02) {
        ctx!.fillStyle = simColor(0.3 + t * 0.7, st.theme);
        ctx!.fillRect(lx, ly + lh * (1 - t), 14, lh * 0.021 + 1);
      }
      ctx!.strokeStyle = ui.border; ctx!.strokeRect(lx, ly, 14, lh);
      ctx!.fillStyle = ui.sub; setFont('min');
      ctx!.fillText('1.0', lx + 18, ly + 8); ctx!.fillText('0.3', lx + 18, ly + lh);
      st.MGEO = { ox, oy, cell, K };
    }

    // 질의 점(◆)과 그 위의 검색어. 검색어도 설명 상자와 원을 피한다.
    function queryLabel([x, y]: [number, number, number], taken: Box[], W: number, H: number) {
      const text = `질의 “${st.curQuery.slice(0, 18)}${st.curQuery.length > 18 ? '…' : ''}”`;
      setFont('small', 'bold');
      const box = labelBox(text, x, y - QUERY_SIZE - 4, 'small', W);
      return { text, box: placeLabel(box, taken, H) };
    }

    function drawQuery([x, y]: [number, number, number], { text, box }: { text: string; box: Box | null }) {
      const { ui } = st.theme;
      ctx!.fillStyle = ui.text; ctx!.strokeStyle = ui.bg; ctx!.lineWidth = 1.5;
      ctx!.beginPath();
      ctx!.moveTo(x, y - QUERY_SIZE); ctx!.lineTo(x + QUERY_SIZE, y);
      ctx!.lineTo(x, y + QUERY_SIZE); ctx!.lineTo(x - QUERY_SIZE, y);
      ctx!.closePath(); ctx!.fill(); ctx!.stroke();
      if (!box) return;
      drawLeader(x, y, QUERY_SIZE, box, ui.text);
      setFont('small', 'bold');
      drawLabel(text, box, ui.text, ui.text);
    }

    function draw() {
      // This effect runs before the menu has read the theme and the text size.
      // Their arrival draws again.
      if (!st.theme.ui.bg || !st.text.min) return;
      const [W, H] = getWH();
      const { ui, name: themeName } = st.theme;
      ctx!.setTransform(st.DPR, 0, 0, st.DPR, 0, 0); ctx!.clearRect(0, 0, W, H);
      if (st.VMODE === 'score') { drawScore(W, H); return; }
      if (st.VMODE === 'matrix') { drawMatrix(W, H); return; }
      drawCubeGrid(W, H);
      drawAxes(W, H);
      const XYZ = st.XYZ;
      if (!XYZ) return;
      const N = st.N;
      const searching = st.hits.size > 0;

      // ---- 전 점 1회 투영 → PBUF (hover pick 도 이 버퍼 재사용) ----
      if (!st.PBUF) { st.PBUF = new Float32Array(N * 3); st.ORD = new Array(N); }
      const PBUF = st.PBUF; const ORD = st.ORD!;
      const f0 = Math.min(W, H) * 0.85;
      const cy = Math.cos(st.yaw), sy = Math.sin(st.yaw), cp = Math.cos(st.pitch), sp = Math.sin(st.pitch);
      for (let i = 0; i < N; i++) {
        const x = XYZ[i * 3], y = XYZ[i * 3 + 1], z = XYZ[i * 3 + 2];
        const x1 = cy * x + sy * z, z1 = -sy * x + cy * z;
        const y2 = cp * y - sp * z1, z2 = sp * y + cp * z1;
        const zc = z2 + st.dist;
        PBUF[i * 3 + 2] = zc;
        if (zc <= 0.05) { PBUF[i * 3] = NaN; PBUF[i * 3 + 1] = NaN; ORD[i] = i; continue; }
        const f = f0 / zc;
        PBUF[i * 3] = W / 2 + x1 * f; PBUF[i * 3 + 1] = H / 2 - y2 * f;
        ORD[i] = i;
      }
      // 깊이 정렬(painter's algorithm): 먼 점부터 그려 가까운 점이 가리게.
      ORD.sort((a, b) => PBUF[b * 3 + 2] - PBUF[a * 3 + 2]);

      // ---- 1패스: 일반 점 — 원근 크기 + 깊이 안개 ----
      const zNear = st.dist - 1.05, zSpan = 2.1;
      for (const i of ORD) {
        if (searching && st.hits.has(st.META[i][0])) continue; // 히트는 2패스
        const px = PBUF[i * 3];
        if (!isFinite(px)) continue;
        const zc = PBUF[i * 3 + 2];
        const t = Math.max(0, Math.min(1, (zc - zNear) / zSpan));
        ctx!.globalAlpha = (searching && st.dimBg) ? 0.10 : (0.95 - 0.62 * t);
        const s = Math.max(0.9, st.psize * 1.9 / zc);
        ctx!.fillStyle = pointColor(st.META[i], st.colorBy)[themeName];
        ctx!.fillRect(px - s / 2, PBUF[i * 3 + 1] - s / 2, s, s);
      }
      ctx!.globalAlpha = 1;

      // 질의→히트 연결선 + 드롭라인
      const qxyz = st.queryXYZ;
      const qp = qxyz ? projPt(qxyz[0], qxyz[1], qxyz[2], W, H) : null;
      if (searching) {
        for (const [cid] of st.hits) {
          const i = st.byChunk.get(cid);
          if (i === undefined || !isFinite(PBUF[i * 3])) continue;
          const px = PBUF[i * 3], py = PBUF[i * 3 + 1];
          const fp = projPt(XYZ[i * 3], -1, XYZ[i * 3 + 2], W, H);
          if (fp) {
            ctx!.strokeStyle = withAlpha(ui.hl, .16); ctx!.lineWidth = 1;
            ctx!.beginPath(); ctx!.moveTo(px, py); ctx!.lineTo(fp[0], fp[1]); ctx!.stroke();
          }
          if (qp) {
            ctx!.strokeStyle = withAlpha(ui.hl, .25); ctx!.lineWidth = 1;
            ctx!.beginPath(); ctx!.moveTo(qp[0], qp[1]); ctx!.lineTo(px, py); ctx!.stroke();
          }
        }
        if (qp && qxyz) {
          const fq = projPt(qxyz[0], -1, qxyz[2], W, H);
          if (fq) {
            ctx!.strokeStyle = withAlpha(ui.text, .3); ctx!.setLineDash([3, 3]); ctx!.lineWidth = 1;
            ctx!.beginPath(); ctx!.moveTo(qp[0], qp[1]); ctx!.lineTo(fq[0], fq[1]); ctx!.stroke(); ctx!.setLineDash([]);
          }
        }
      }
      // 2패스: 검색 히트 — 상위 히트 강조. 이름은 모든 원, 질의, 축 이름을 피해 놓는다.
      const marks: (HitMark & { cid: string })[] = [];
      for (const [cid, h] of st.hits) {
        const i = st.byChunk.get(cid);
        const p = i === undefined ? null : projPt(XYZ[i * 3], XYZ[i * 3 + 1], XYZ[i * 3 + 2], W, H);
        if (i === undefined || !p) continue;
        const r = h.rank <= TOP_HITS ? Math.max(9, 5 + h.score * 7) : 4 + h.score * 6;
        marks.push({ cid, x: p[0], y: p[1], r, rank: h.rank, name: st.META[i][1], score: h.score.toFixed(2) });
      }
      const taken = [...overlayBoxes(), ...marks.map(({ x, y, r }) => around(x, y, r))];
      if (qp) taken.push(around(qp[0], qp[1], QUERY_SIZE));
      const query = qp && queryLabel(qp, taken, W, H);
      if (query?.box) taken.push(query.box);
      drawAxisNames(taken, W, H);
      drawHitLabels(marks.filter((m) => m.rank <= NAMED_HITS[st.labelMode]), taken, W, H);
      // 가까이 모인 원은 순위가 높을수록 위에 온다.
      for (const { cid, x, y, r, rank } of marks.reverse()) {
        drawHit(x, y, r, rank, hitColor(rank <= TOP_HITS, cid === st.selChunk));
      }
      if (query) drawQuery(qp, query);
      // 선택/hover 링
      for (const [idx, color] of [[st.selIdx, ui.text], [st.hoverIdx, ui.sub]] as [number, string][]) {
        if (idx < 0) continue;
        const p = projPt(XYZ[idx * 3], XYZ[idx * 3 + 1], XYZ[idx * 3 + 2], W, H);
        if (p) { ctx!.strokeStyle = color; ctx!.lineWidth = 1.6; ctx!.beginPath(); ctx!.arc(p[0], p[1], 7, 0, 7); ctx!.stroke(); }
      }
    }
    drawRef.current = draw;

    function resize() {
      const [W, H] = getWH();
      canvas!.width = W * st.DPR; canvas!.height = H * st.DPR;
      draw();
    }

    // ---- pick: draw() 가 채운 투영 버퍼 재사용 (O(N) 스캔) ----
    function pick(mx: number, my: number): number {
      const PBUF = st.PBUF;
      if (!PBUF) return -1;
      let best = -1, bd = 81; // 9px^2
      const scan = st.hits.size > 0
        ? [...st.hits.keys()].map((c) => st.byChunk.get(c)).filter((i): i is number => i !== undefined)
        : null;
      const check = (i: number) => {
        const px = PBUF[i * 3]; if (!isFinite(px)) return;
        const d = (px - mx) ** 2 + (PBUF[i * 3 + 1] - my) ** 2; if (d < bd) { bd = d; best = i; }
      };
      if (scan) scan.forEach(check); else { for (let i = 0; i < st.N; i++) check(i); }
      return best;
    }

    // ---- 인터랙션 ----
    let dragging = false, moved = false, lx = 0, ly = 0;

    const onCanvasMouseDown = (e: MouseEvent) => {
      if (st.VMODE !== 'space') return;
      dragging = true; moved = false; lx = e.clientX; ly = e.clientY; canvas!.style.cursor = 'grabbing';
    };
    const onWindowMouseUp = () => { dragging = false; canvas!.style.cursor = 'grab'; };
    const onWindowMouseMove = (e: MouseEvent) => {
      if (dragging) {
        if (Math.abs(e.clientX - lx) + Math.abs(e.clientY - ly) > 2) moved = true;
        st.yaw += (e.clientX - lx) * 0.006; st.pitch += (e.clientY - ly) * 0.006;
        st.pitch = Math.max(-1.5, Math.min(1.5, st.pitch));
        lx = e.clientX; ly = e.clientY; draw();
      }
    };
    const onCanvasWheel = (e: WheelEvent) => {
      if (st.VMODE !== 'space') return; e.preventDefault();
      st.dist = Math.max(0.6, Math.min(8, st.dist * (e.deltaY > 0 ? 1.08 : 0.93))); draw();
    };

    const onCanvasHover = (e: MouseEvent) => {
      if (dragging) return;
      const r = canvas!.getBoundingClientRect(), mx = e.clientX - r.left, my = e.clientY - r.top;
      const tip = tipRef.current;
      if (!tip) return;
      // ---- 점수 축 모드: SGEO 기반 hover ----
      if (st.VMODE === 'score') {
        let g: SGeo | null = null;
        for (const s of st.SGEO) { if ((s.x - mx) ** 2 + (s.y - my) ** 2 <= (s.r + 4) ** 2) { g = s; break; } }
        if (g && st.QRES && st.QRES.hits) {
          const h = st.QRES.hits[g.idx];
          st.selChunk = h.chunk_id;
          tip.style.display = 'block'; tip.style.left = (mx + 14) + 'px'; tip.style.top = (my + 10) + 'px';
          tip.replaceChildren(
            createTipElement('b', `#${g.idx + 1} ${hitName(h)}`),
            document.createElement('br'),
            createTipElement('span', `종합 점수 ${h.score.normalized.toFixed(3)}`, 'var(--danger)'),
            h.score.dense != null ? ` · 코사인 유사도 ${h.score.dense.toFixed(3)}` : '',
            document.createElement('br'),
            hitReference(h),
          );
        } else { st.selChunk = null; tip.style.display = 'none'; }
        draw(); return;
      }
      // ---- 행렬 모드: 셀 hover ----
      if (st.VMODE === 'matrix') {
        if (st.MGEO && st.QRES && st.QRES.sim && st.QRES.hits) {
          const j = Math.floor((mx - st.MGEO.ox) / st.MGEO.cell), i = Math.floor((my - st.MGEO.oy) / st.MGEO.cell);
          if (i >= 0 && j >= 0 && i < st.MGEO.K && j < st.MGEO.K) {
            const v = st.QRES.sim[i] ? st.QRES.sim[i][j] : null;
            const a = st.QRES.hits[i], b = st.QRES.hits[j];
            tip.style.display = 'block'; tip.style.left = (mx + 14) + 'px'; tip.style.top = (my + 10) + 'px';
            tip.replaceChildren(
              createTipElement('b', `#${i + 1} × #${j + 1}`),
              ' = ',
              createTipElement('b', v == null ? '-' : v.toFixed(3), 'var(--danger)'),
              document.createElement('br'),
              `${hitName(a)} ↔ ${hitName(b)}`,
            );
            return;
          }
        }
        tip.style.display = 'none'; return;
      }
      if (!st.XYZ) return;
      const best = pick(mx, my);
      st.hoverIdx = best;
      if (best >= 0) {
        const m = st.META[best];
        tip.style.display = 'block'; tip.style.left = (mx + 14) + 'px'; tip.style.top = (my + 10) + 'px';
        const nodes: (Node | string)[] = [
          createTipElement('b', String(m[1] ?? '')),
          ' ',
          createTipElement('span', String(m[5] ?? ''), 'var(--sub)'),
          document.createElement('br'),
          fileReference(m[2] ?? '', m[6]),
          document.createElement('br'),
          createTipElement('span', `${m[3] || '-'} · ${m[4] ?? ''}${m[7] === 1 ? ' · test' : ''}`, 'var(--sub)'),
        ];
        if (m[8] != null && m[8] >= 0) {
          const dot = document.createElement('span');
          dot.className = styles.dot;
          dot.style.backgroundColor = domColor(clusterColor(m[8]));
          nodes.push(
            document.createElement('br'),
            dot,
            createTipElement('span', `군집: ${st.CLUSTER_LABELS[m[8]] || ('c' + m[8])}`, 'var(--sub)'),
          );
        }
        tip.replaceChildren(...nodes);
      } else tip.style.display = 'none';
      draw();
    };

    const onCanvasClick = (e: MouseEvent) => {
      if (moved || !st.XYZ || st.VMODE !== 'space') return;
      const r = canvas!.getBoundingClientRect();
      const best = pick(e.clientX - r.left, e.clientY - r.top);
      st.selIdx = best;
      if (best >= 0) {
        const m = st.META[best];
        setDetailNode(
          <>
            <b>{m[1]}</b> <span style={{ color: 'var(--sub)' }}>{m[5]}</span><br />
            {fileReference(m[2], m[6])}<br />
            category: {m[3] || '-'} · lang: {m[4]}
            {m[7] === 1 ? <> · <span style={{ color: 'var(--danger)' }}>test</span></> : null}<br />
            {(m[8] != null && m[8] >= 0)
              ? <><span className={styles.dot} style={{ background: domColor(clusterColor(m[8])) }} />군집: {st.CLUSTER_LABELS[m[8]] || ('c' + m[8])}<br /></>
              : null}
            <span style={{ color: 'var(--sub)' }}>chunk {m[0].slice(0, 16)}…</span>
          </>,
        );
      } else {
        setDetailNode(null);
      }
      draw();
    };

    canvas.addEventListener('mousedown', onCanvasMouseDown);
    window.addEventListener('mouseup', onWindowMouseUp);
    window.addEventListener('mousemove', onWindowMouseMove);
    canvas.addEventListener('wheel', onCanvasWheel, { passive: false });
    canvas.addEventListener('mousemove', onCanvasHover);
    canvas.addEventListener('click', onCanvasClick);
    window.addEventListener('resize', resize);

    // ---- Boot ----
    (async () => {
      try {
        const payload = await atlasApi.vectorAtlasProjection();
        st.N = payload.n || 0;
        st.XYZ = new Float32Array(payload.xyz || []);
        st.META = payload.meta || [];
        st.CLUSTER_LABELS = payload.cluster_labels || [];
        st.byChunk = new Map();
        st.META.forEach((m, i) => st.byChunk.set(m[0], i));
        const cfg: Config = {
          dim: payload.dim,
          evr: payload.evr,
          db: payload.db || 'knowledge.db',
          model: payload.model || '',
          projection: Boolean(payload.projection),
          axes: payload.axes ?? null,
        };
        setConfig(cfg);
        setLanguages([...new Set(st.META.map((m) => m[4]).filter(Boolean))].sort());
        st.AXES = (cfg.axes && cfg.axes.length === 3) ? cfg.axes : null;
        setDataLoaded(true);
        setStatusNode(<>{st.N.toLocaleString()} chunks loaded — type to query /api/v2/vector/search</>);
        resize();
      } catch {
        setStatusNode(
          <span className={styles.err}>Failed to load /api/v2/vector/atlas-projection</span>,
        );
      }
    })();
    resize();

    return () => {
      canvas.removeEventListener('mousedown', onCanvasMouseDown);
      window.removeEventListener('mouseup', onWindowMouseUp);
      window.removeEventListener('mousemove', onWindowMouseMove);
      canvas.removeEventListener('wheel', onCanvasWheel);
      canvas.removeEventListener('mousemove', onCanvasHover);
      canvas.removeEventListener('click', onCanvasClick);
      window.removeEventListener('resize', resize);
      if (st.rotTimer != null) cancelAnimationFrame(st.rotTimer);
      if (timerRef.current != null) clearTimeout(timerRef.current);
      drawRef.current = null;
    };
  }, []);

  // ---- 컨트롤 핸들러 ----
  const onColorBy = (v: number) => { setColorBy(v); stateRef.current.colorBy = v; drawRef.current?.(); };
  const onPsize = (v: number) => { setPsize(v); stateRef.current.psize = v; drawRef.current?.(); };
  const onLabels = (v: string) => { setLabelMode(v); stateRef.current.labelMode = v; drawRef.current?.(); };
  const onDimBg = (v: boolean) => { setDimBg(v); stateRef.current.dimBg = v; drawRef.current?.(); };
  const onCamReset = () => {
    const st = stateRef.current;
    st.yaw = CAM0.yaw; st.pitch = CAM0.pitch; st.dist = CAM0.dist; drawRef.current?.();
  };
  const onAutoRot = () => {
    const st = stateRef.current;
    if (st.rotTimer != null) { cancelAnimationFrame(st.rotTimer); st.rotTimer = null; setAutoRot(false); return; }
    setAutoRot(true);
    const spin = () => { st.rotTimer = requestAnimationFrame(spin); st.yaw += 0.0035; drawRef.current?.(); };
    spin();
  };
  const onMode = (m: ViewMode) => {
    const st = stateRef.current;
    st.VMODE = m; setVmode(m);
    setCvLegendVisible(m === 'space' && st.hits.size > 0);
    if (tipRef.current) tipRef.current.style.display = 'none';
    drawRef.current?.();
  };

  // ---- 범례 (색 기준 · 데이터 변경 시 갱신) — JSX 로 렌더 ----
  const legendItems = (): ReactNode => {
    const META = stateRef.current.META;
    if (!dataLoaded || META.length === 0) return '—';
    if (colorBy === 8) {
      const cnt: Record<number, number> = {};
      META.forEach((m) => { const c = m[8]; if (c != null && c >= 0) cnt[c] = (cnt[c] || 0) + 1; });
      return Object.entries(cnt).sort((a, b) => b[1] - a[1]).slice(0, 16).map(([id, n]) => (
        <div key={id}>
          <span className={styles.dot} style={{ background: domColor(clusterColor(+id)) }} />
          {stateRef.current.CLUSTER_LABELS[+id] || ('c' + id)} <span style={{ color: 'var(--sub)' }}>{n}</span>
        </div>
      ));
    }
    const cnt: Record<string, number> = {};
    META.forEach((m) => { const v = legendValue(m, colorBy); cnt[v] = (cnt[v] || 0) + 1; });
    return Object.entries(cnt).sort((a, b) => b[1] - a[1]).slice(0, 10).map(([v, n]) => (
      <div key={v}>
        <span className={styles.dot} style={{ background: domColor(categoryColor(v)) }} />
        {v || '(없음)'} <span style={{ color: 'var(--sub)' }}>{n}</span>
      </div>
    ));
  };

  const dimText = config?.dim ? `${config.dim}차원 ` : '';
  const evrSum = (config?.evr || []).reduce((sum, v) => sum + v, 0);
  const evrText = evrSum > 0 ? `설명분산 ${(evrSum * 100).toFixed(1)}%` : '';

  return (
    <div className={styles.atlas}>
      <header className={styles.header}>
        <h1>ckv <b>Atlas</b></h1>
        <input
          className={styles.q}
          value={query}
          onChange={(e) => onQueryInput(e.target.value)}
          aria-label="검색 질의"
          placeholder={'자연어 질의 — 예: "설정 파일을 읽는 함수" · "입력값 검증" (입력하면 바로 검색)'}
          autoFocus
        />
        <select
          aria-label="결과 수"
          value={kValue}
          onChange={(e) => { setKValue(e.target.value); stateRef.current.k = e.target.value; rerunSearch(); }}
        >
          <option>10</option>
          <option>20</option>
          <option>30</option>
        </select>
        <select
          aria-label="언어"
          value={langValue}
          onChange={(e) => { setLangValue(e.target.value); stateRef.current.lang = e.target.value; rerunSearch(); }}
        >
          <option value="">전체 언어</option>
          {languages.map((lang) => <option key={lang}>{lang}</option>)}
        </select>
        <span style={{ display: 'flex', gap: 4 }}>
          <button
            className={`${styles.btn} ${vmode === 'space' ? styles.on : ''}`}
            onClick={() => onMode('space')}
            title="전체 분포·군집 — '무엇끼리 뭉치나'"
          >공간 3D</button>
          <button
            className={`${styles.btn} ${vmode === 'score' ? styles.on : ''}`}
            onClick={() => onMode('score')}
            title="검색 결과의 종합 점수 분포 — '점수 차이가 얼마나 나나'"
          >점수 축</button>
          <button
            className={`${styles.btn} ${vmode === 'matrix' ? styles.on : ''}`}
            onClick={() => onMode('matrix')}
            title="히트 간 유사도 행렬 — '결과가 중복인가 다양한가'"
          >유사도 행렬</button>
        </span>
      </header>

      <div className={styles.status}>{statusNode}</div>

      <div className={styles.wrap}>
        <div className={styles.side}>
          <h3>DATA</h3>
          <div className={styles.kv}>
            {config ? (
              <>
                points <b>{stateRef.current.N.toLocaleString()}</b> · dim <b>{config.dim || 'n/a'}</b><br />
                PCA EVR: <b>{(config.evr || []).map((v) => (v * 100).toFixed(1) + '%').join(' / ') || '-'}</b><br />
                db: {config.db.split('/').slice(-2).join('/')}<br />
                model: <b>{config.model || 'n/a'}</b> · query projection {config.projection ? 'ON' : 'OFF'}
              </>
            ) : '—'}
          </div>

          <h3>좌표축 (PC1 · PC2 · PC3)</h3>
          <div className={styles.kv}>
            PCA <b>주성분</b> 축 — {dimText}임베딩을 분산이 가장 큰 세 방향으로 투영.
          </div>
          <div className={styles.kv} style={{ marginTop: 4 }}>
            축에 고정된 의미는 없으며 축 끝의 이름은 <b>그쪽 끝에 있는 청크의 이름</b>.
            검색 순위는 화면 거리가 아니라 오른쪽 목록이 기준.
          </div>

          <h3>표시 설정</h3>
          <div className={styles.row}>
            <label htmlFor="atlas-color-by">색 기준</label>
            <select id="atlas-color-by" value={colorBy} onChange={(e) => onColorBy(+e.target.value)}>
              <option value={8}>cluster (의미 군집)</option>
              <option value={3}>category</option>
              <option value={4}>language</option>
              <option value={5}>kind</option>
              <option value={7}>test 여부</option>
            </select>
          </div>
          <div className={styles.row}>
            <label htmlFor="atlas-point-size">점 크기</label>
            <input
              id="atlas-point-size" type="range" min={1} max={6} step={0.5} value={psize}
              onChange={(e) => onPsize(+e.target.value)} style={{ flex: 1 }}
            />
          </div>
          <div className={styles.row}>
            <label htmlFor="atlas-labels">라벨</label>
            <select id="atlas-labels" value={labelMode} onChange={(e) => onLabels(e.target.value)}>
              <option value="hits">히트 상위 5</option>
              <option value="none">없음</option>
              <option value="hits10">히트 상위 10</option>
            </select>
          </div>
          <div className={styles.row}>
            <label htmlFor="atlas-dim">검색 시 배경 dim</label>
            <input id="atlas-dim" type="checkbox" checked={dimBg} onChange={(e) => onDimBg(e.target.checked)} />
          </div>

          <h3>카메라</h3>
          <div className={styles.row}>
            <button className={styles.btn} onClick={onCamReset}>리셋</button>
            <button className={`${styles.btn} ${autoRot ? styles.on : ''}`} onClick={onAutoRot}>자동 회전</button>
          </div>

          <h3>범례 <span style={{ color: 'var(--sub)', fontWeight: 400 }}>{`(${LEGEND_NAMES[colorBy]})`}</span></h3>
          <div className={styles.legend}>{legendItems()}</div>

          <h3>선택한 점</h3>
          {detailNode
            ? <div className={styles.detail} style={{ display: 'block' }}>{detailNode}</div>
            : <div className={styles.kv}>공간 3D 화면에서 점을 클릭하면 여기에 정보가 표시됩니다.</div>}
        </div>

        <div className={styles.center} ref={centerRef}>
          <canvas className={styles.cv} ref={canvasRef} />
          <div className={styles.tip} ref={tipRef} />
          <div className={styles.cvLegend} data-overlay="" style={{ display: cvLegendVisible ? 'block' : 'none' }}>
            <div>
              <span style={{ display: 'inline-block', width: 10, height: 10, borderRadius: '50%', background: 'var(--hl)', border: '1.5px solid var(--panel)', boxShadow: '0 0 0 1px var(--hl)', marginRight: 6, verticalAlign: 'middle' }} />
              <b>검색 히트</b> — 숫자 = 검색 순위 · <b style={{ color: 'var(--on-accent)', background: 'var(--hl)' }}>원(1~5)</b> = top-5, <b style={{ color: 'var(--danger)', background: 'var(--danger-bg)' }}>원</b> = 6위 이하 (크기 = 종합 점수)
            </div>
            {panelData?.query_xyz ? (
              <div>
                <span style={{ display: 'inline-block', width: 9, height: 9, background: 'var(--text)', transform: 'rotate(45deg)', margin: '0 7px 0 1px', verticalAlign: 'middle' }} />
                <b>질의 임베딩 위치</b> — 검색어를 임베딩해 같은 공간에 투영{config?.model ? ` (${config.model})` : ''}
              </div>
            ) : null}
            <div style={{ color: 'var(--sub)', marginTop: 2 }}>
              화면 거리 = PCA 3D <b>근사</b>{evrText ? `(${evrText})` : ''} — 검색 순위(오른쪽 목록)와 다를 수 있음.
              연결선은 질의→히트 관계 표시.
            </div>
          </div>
          <div className={styles.hint} data-overlay="">{HINTS[vmode]}</div>
        </div>

        <div className={styles.right}>
          {panelData === undefined ? (
            <div className={styles.empty}>질의를 입력하면 {config ? <b>{config.db}</b> : '이 DB'}에서 검색하고, 히트가 공간에서 붉게 표시됩니다.</div>
          ) : panelData === null ? (
            <div className={styles.empty}>질의를 입력하면 검색합니다.</div>
          ) : (panelData.hits && panelData.hits.length > 0) ? (
            <>
              <div className={styles.basis}>{SCORE_NOTES[panelData.metadata?.mode ?? ''] ?? SCORE_NOTES.hybrid}</div>
              {panelData.hits.map((h, i) => (
                <div
                  key={h.chunk_id}
                  className={`${styles.hit} ${hoverHit === h.chunk_id ? styles.sel : ''}`}
                  onMouseEnter={() => { stateRef.current.selChunk = h.chunk_id; setHoverHit(h.chunk_id); drawRef.current?.(); }}
                  onMouseLeave={() => { stateRef.current.selChunk = null; setHoverHit(null); drawRef.current?.(); }}
                >
                  <div className={styles.top}>
                    <span className={styles.rank}>{i + 1}</span>
                    <span className={styles.sym} title={hitName(h)}>{shortSymbolName(hitName(h))}</span>
                    <span className={styles.score}>
                      종합 {h.score.normalized.toFixed(3)}
                      {h.score.dense != null ? <span className={styles.cosine}>코사인 {h.score.dense.toFixed(3)}</span> : null}
                    </span>
                  </div>
                  <div className={styles.file}>
                    {hitReference(h)}{h.category ? ` · ${h.category}` : ''}
                  </div>
                  {h.snippet ? <pre>{h.snippet}</pre> : null}
                </div>
              ))}
            </>
          ) : (
            <div className={styles.empty}>결과 없음</div>
          )}
        </div>
      </div>
    </div>
  );
}
