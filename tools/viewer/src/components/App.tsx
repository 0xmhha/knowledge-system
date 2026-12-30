'use client';

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { flushSync } from 'react-dom';
import { connectBackend } from '@/lib/api';
import type { IAPI } from '@/lib/api';
import { useStore } from '@/store/store';
import { cycleColorMode, leaveEmptyCommunityMode } from '@/lib/colorMode';
import { recomputeVisible } from '@/lib/depth';
import { describeError } from '@/lib/loadEdges';
import { isKeyTaken } from '@/lib/ownKeys';
import { NO_KINDS, sameItems, sameShownKinds, type ShownKinds } from '@/lib/shownKinds';
import GraphCanvas from './GraphCanvas';
import type { GraphCanvasHandle, Rendered } from './GraphCanvas';
import FocusView from './focus/FocusView';
import SideNav from './SideNav';
import HelpOverlay from './HelpOverlay';
import FirstTimeOverlay from './FirstTimeOverlay';
import TopBar from './TopBar';
import BottomBar from './BottomBar';
import NodeList from './NodeList';
import NodeDetail from './NodeDetail';
import Legend from './Legend';
import EdgeTypeFilters from './EdgeTypeFilters';
import NodeTypeFilters from './NodeTypeFilters';
import TraceControls from './TraceControls';
import CanvasLegend from './CanvasLegend';
import CallFlow from './CallFlow';
import RecoveryPanel from './RecoveryPanel';
import SymbolDeepLink from './SymbolDeepLink';
import TicketIndex from './TicketIndex';
import { DEFAULT_EDGE_TYPES } from '@/lib/edges';
import type { NodeId, ViewMode, ColorMode, TraceDirection } from '@/types';

const TRACE_DIR_CYCLE: TraceDirection[] = ['callers', 'both', 'callees'];

const SIDENAV_WIDTH = 52;
// The call flow column, as clamp(min, share of the window, max).
const CALLFLOW_MIN = 220;
const CALLFLOW_MAX = 300;
const CALLFLOW_SHARE = 0.22;
// The focus view needs this width for readable names on both sides. Without it
// the view takes the place of the call flow column, and an open legend lies over
// the picture instead of next to it.
const MIN_FOCUS_WIDTH = 520;

const reportGraphLoadError = (e: unknown): void => {
  useStore.getState().setLoadError(`Could not load the graph (${describeError(e)}).`);
};

export default function App() {
  const [api, setApi] = useState<IAPI | null>(null);
  const [srcInfo, setSrcInfo] = useState('');
  const [stale, setStale] = useState<{ src: string; cur: string } | null>(null);
  // Right-panel visibility (false = open, true = hidden). Default
  // OPEN on SSR + first client render so static export HTML matches
  // the hydrated DOM (avoids React #418); a useEffect below pulls the
  // user's stored preference one frame later.
  const [panelHidden, setPanelHidden] = useState<boolean>(false);
  // Panel column width (px). Bounds: 240 floor / 800 cap. SSR-safe
  // default 360 mirrors the CSS clamp max so first paint is consistent
  // before the stored value applies.
  const [panelWidth, setPanelWidth] = useState<number>(360);
  useEffect(() => {
    if (typeof localStorage === 'undefined') return;
    try {
      // Only treat the panel as hidden when the user has explicitly
      // set it to '0'. Any other value (null, '1', leftover) → open.
      if (localStorage.getItem('ckg.panelOpen') === '0') {
        setPanelHidden(true);
      }
      const raw = parseInt(localStorage.getItem('ckg.panelWidth') ?? '', 10);
      if (Number.isFinite(raw)) {
        setPanelWidth(Math.min(800, Math.max(240, raw)));
      }
    } catch { /* ignore */ }
  }, []);
  const panelWidthRef = useRef(panelWidth);
  panelWidthRef.current = panelWidth;
  const shownCallflowWidthRef = useRef(0);
  const setPanelOpen = useCallback((open: boolean) => {
    setPanelHidden(!open);
    try { localStorage.setItem('ckg.panelOpen', open ? '1' : '0'); } catch { /* ignore */ }
  }, []);
  const [helpOpen, setHelpOpen] = useState(false);

  const searchRef = useRef<HTMLInputElement>(null);
  const nodeTypesRef = useRef<HTMLDivElement>(null);
  const showFilters = useCallback(() => {
    // A closed panel has no width, so it has to be open before the focus can
    // scroll the section into view.
    flushSync(() => setPanelOpen(true));
    nodeTypesRef.current?.focus();
  }, [setPanelOpen]);

  // The details of a newly selected node start at its name. Nothing else moves
  // what the user scrolled to.
  const panelBodyRef = useRef<HTMLDivElement>(null);
  const selectedId = useStore(s => s.selectedId);
  useLayoutEffect(() => {
    if (selectedId && panelBodyRef.current) panelBodyRef.current.scrollTop = 0;
  }, [selectedId]);

  const forceGraphRef = useRef<GraphCanvasHandle>(null);
  const focusViewRef = useRef<GraphCanvasHandle>(null);
  // canvasHostRef + canvasSize: ResizeObserver on .canvas-host feeds
  // explicit width/height props into GraphCanvas → ForceGraph. Without
  // this, the canvas measured its parent only on mount; subsequent
  // browser resizes or panel-toggle column changes left the WebGL/2D
  // canvas at its original dimensions, clipping nodes near the edges.
  const canvasHostRef = useRef<HTMLDivElement>(null);
  const [canvasSize, setCanvasSize] = useState<{ w: number; h: number }>({ w: 0, h: 0 });
  // mapSize follows canvasSize only while the map is shown. A covered map keeps
  // its size, and with it the camera the user comes back to.
  const [mapSize, setMapSize] = useState<{ w: number; h: number }>({ w: 0, h: 0 });
  // legendWidth is 0 while the legend is closed.
  const [legendWidth, setLegendWidth] = useState(0);
  const isLegendBeside = canvasSize.w - legendWidth >= MIN_FOCUS_WIDTH;
  const [focusKinds, setFocusKinds] = useState<ShownKinds>(NO_KINDS);
  const onFocusKinds = useCallback((next: ShownKinds) => {
    setFocusKinds(prev => (sameShownKinds(prev, next) ? prev : next));
  }, []);
  // H: viewerReady — hide the canvas until ForceGraph's simulation has
  // settled (onEngineStop). Without this the user sees the camera
  // animate from its default frustum to the zoom-to-fit framing, which
  // reads as a janky zoom-out the moment they load the page. Hidden
  // canvas + opacity fade in gives a clean "graph just appeared".
  const [viewerReady, setViewerReady] = useState(false);
  // rendered: how many nodes and edges pass the filters and are drawn, and of
  // which kinds, as the canvas reports it.
  const [rendered, setRendered] = useState<Rendered>({ nodes: 0, edges: 0, kinds: NO_KINDS });
  // mounted: false during SSR / first render. We hold off the inline
  // grid-template-columns until after mount so the SSR HTML defers to
  // the CSS fallback (which is vw / clamp-based and adapts to the
  // actual viewport). Without this, the static export bakes the
  // 1920-default windowSize into the markup and small monitors first
  // see a layout sized for 1920 — panel right-edge falls outside the
  // viewport and its scrollbar with it.
  const [mounted, setMounted] = useState(false);
  useEffect(() => { setMounted(true); }, []);
  // windowSize: track viewport so panelWidth + nav + callflow stay
  // inside the available width.
  //
  // Lazy initializer reads window.innerWidth on the first client render
  // so the inline grid template never starts from a stale 1920 default.
  // useLayoutEffect (not useEffect) keeps the resize handler attached
  // before the browser paints, so even an immediate resize between
  // hydration and first paint is captured. Hydration safety: the inline
  // grid template stays unset until `mounted` (one tick later), so SSR
  // and the very first client render still agree on the markup.
  const [windowSize, setWindowSize] = useState<{ w: number; h: number }>(() => ({
    w: typeof window !== 'undefined' ? window.innerWidth : 1920,
    h: typeof window !== 'undefined' ? window.innerHeight : 1080,
  }));
  useLayoutEffect(() => {
    if (typeof window === 'undefined') return;
    setWindowSize({ w: window.innerWidth, h: window.innerHeight });
    const onResize = () => setWindowSize({ w: window.innerWidth, h: window.innerHeight });
    window.addEventListener('resize', onResize);
    return () => window.removeEventListener('resize', onResize);
  }, []);
  const anchorId = useStore(s => s.anchorId);
  const isMapCovered = anchorId !== null;
  const measureCanvas = useCallback(() => {
    const el = canvasHostRef.current;
    if (!el) return;
    const size = { w: el.clientWidth, h: el.clientHeight };
    // Keep the object when nothing changed, so ForceGraph does not resize.
    const update = (prev: typeof size) =>
      (prev.w === size.w && prev.h === size.h ? prev : size);
    setCanvasSize(update);
    if (useStore.getState().anchorId === null) setMapSize(update);
  }, []);
  useEffect(() => {
    const el = canvasHostRef.current;
    if (!el) return;
    const ro = new ResizeObserver(measureCanvas);
    ro.observe(el);
    return () => ro.disconnect();
  }, [measureCanvas]);
  // The call flow column comes and goes with the focus view. Measure before the
  // next paint, so the map never shows at the narrower size.
  useLayoutEffect(measureCanvas, [measureCanvas, isMapCovered]);

  const commit = useStore(s => s.commit);
  const setLastRenderMs = useStore(s => s.setLastRenderMs);
  const setViewMode = useStore(s => s.setViewMode);
  const setColorMode = useStore(s => s.setColorMode);
  const setLayoutMode = useStore(s => s.setLayoutMode);
  const layoutMode = useStore(s => s.layoutMode);
  const hydrateFromStorage = useStore(s => s.hydrateFromStorage);

  // Apply persisted preferences (graphModeIsolation, firstTimeSeen,
  // hiddenNodeKinds) AFTER React hydration commits the static
  // markup. The store's initial values are SSR-safe defaults, so the
  // build-time HTML matches the first client render — only the second
  // render flips these to the user's stored values, eliminating
  // React #418 (hydration mismatch) without sacrificing persistence.
  useEffect(() => {
    hydrateFromStorage();
  }, [hydrateFromStorage]);
  const loadError = useStore(s => s.loadError);
  const setLoadError = useStore(s => s.setLoadError);
  const setTraceDirection = useStore(s => s.setTraceDirection);
  const onListPick = useStore(s => s.selectNode);
  const onShowMap = useStore(s => s.showMap);
  const onBack = useStore(s => s.goBack);
  const historyDepth = useStore(s => s.historyStack.length);
  // A link to a symbol promises its details, so it also opens the panel. The
  // stored preference stays as it is.
  const onSymbolLink = useCallback((id: NodeId) => {
    setPanelHidden(false);
    onListPick(id);
  }, [onListPick]);

  // Boot: find the backend, restore prefs, push initial commit.
  useEffect(() => {
    let cancelled = false;
    (async () => {
      const { api: a, manifest } = await connectBackend();
      if (cancelled) return;
      setApi(a);

      try {
        const vm = (typeof localStorage !== 'undefined' && localStorage.getItem('ckg.viewMode')) as ViewMode | null;
        if (vm === '2d' || vm === '3d') setViewMode(vm);
        const cm = (typeof localStorage !== 'undefined' && localStorage.getItem('ckg.colorMode')) as ColorMode | null;
        if (cm === 'lang' || cm === 'community' || cm === 'type') setColorMode(cm);
        const lm = typeof localStorage !== 'undefined' ? localStorage.getItem('ckg.layoutMode') : null;
        if (lm === 'force' || lm === 'dag') setLayoutMode(lm);
      } catch { /* localStorage may be blocked */ }

      setSrcInfo(manifest?.src_root ?? '');
      if (manifest?.graph_stale && manifest.src_commit && manifest.current_commit) {
        setStale({ src: manifest.src_commit, cur: manifest.current_commit });
      }

      // Boot-time edge count fetch — total count per edge type across the
      // whole graph (NOT visibleIds-restricted). Powers EdgeFilters axis-
      // weight badges. Fail-soft: empty object on error so the UI degrades
      // to no badges rather than crashing on older backends.
      a.edgeCounts().then(counts => {
        if (!cancelled) useStore.getState().setEdgeCountsByType(counts);
      }).catch((e) => console.warn('edgeCounts fetch failed', e));

      const t0 = performance.now();
      try {
        const g = await recomputeVisible(a);
        if (cancelled) return;
        leaveEmptyCommunityMode();
        commit(g);
        // No layout will settle for an empty graph, so show the canvas now.
        if (g.visibleIds.size === 0) setViewerReady(true);
        requestAnimationFrame(() => setLastRenderMs(performance.now() - t0));
      } catch (e) {
        if (cancelled) return;
        setViewerReady(true);
        reportGraphLoadError(e);
      }
    })();
    return () => { cancelled = true; };
  }, [commit, setColorMode, setLastRenderMs, setViewMode, setLayoutMode]);

  const navigate = useCallback(async (mutator: () => Promise<void>) => {
    if (!api) return;
    const t0 = performance.now();
    try {
      await mutator();
    } catch (e) {
      reportGraphLoadError(e);
    }
    requestAnimationFrame(() => setLastRenderMs(performance.now() - t0));
  }, [api, setLastRenderMs]);

  // Re-run the boot fetch when excludeTests toggles AFTER initial boot.
  // Uses zustand's `subscribe` (enabled by the subscribeWithSelector
  // middleware on the store) rather than a React-effect-with-ref dance:
  // the previous ref-based equality check could lose a transition when
  // a hydration write + a user click landed in the same tick — both
  // triggered a single effect with the latest value, and the ref
  // moved to the latest value without firing the refetch. Direct store
  // subscription fires exactly on transition and ignores the initial
  // value, so the OFF→ON / ON→OFF round-trip is symmetric.
  //
  // requestId pattern handles fast successive toggles: each fetch tags
  // itself with an incrementing id, and only the latest id is allowed
  // to commit. An in-flight fetch from a stale toggle gets dropped.
  useEffect(() => {
    if (!api) return;
    let currentRequestId = 0;
    const refetch = async () => {
      const reqId = ++currentRequestId;
      try {
        const g = await recomputeVisible(api);
        if (reqId !== currentRequestId) return;  // superseded
        commit(g);
      } catch (e) {
        if (reqId === currentRequestId) reportGraphLoadError(e);
      }
    };
    // The store subscriptions share the same requestId guard so a
    // user who flips excludeTests AND nodeLimit in rapid succession
    // ends up with exactly the LATEST fetch committed. Older fetches
    // resolve quietly without overwriting the user's intent.
    const unsubA = useStore.subscribe((s) => s.excludeTests, refetch);
    const unsubB = useStore.subscribe((s) => s.nodeLimit, refetch);
    // Hiding a kind only changes what is drawn. Showing one needs a fetch
    // when the current seed was loaded without it.
    const unsubC = useStore.subscribe((s) => s.hiddenNodeKinds, (hidden) => {
      const seeded = useStore.getState().seedHiddenKinds;
      if ([...seeded].some(k => !hidden.has(k))) refetch();
    });
    return () => {
      currentRequestId = Number.POSITIVE_INFINITY;  // invalidate any in-flight
      unsubA();
      unsubB();
      unsubC();
    };
  }, [api, commit]);

  const onHome = useCallback(async () => {
    if (!api) return;
    // Leaving the focus view keeps the ring around the node on the map. Home on
    // the map itself clears it.
    if (useStore.getState().walk) onShowMap();
    else useStore.setState({ markedId: null });
    // Home = "reset to initial state". Wipe exploration + filter state
    // (selection, search, trace direction, edge-type whitelist,
    // graph-isolation, community dim/isolate) but preserve
    // the user's display preferences (viewMode, colorMode, text size,
    // panel open state, edgeFiltersCollapsed) and one-shot flags
    // (firstTimeSeen). Zustand setState merges partials atomically so
    // subscribers re-render once instead of N times across individual
    // setters.
    useStore.setState({
      selectedId: null,
      searchQuery: '',
      searchResults: null,
      edgeTypeWhitelist: new Set(DEFAULT_EDGE_TYPES),
      graphModeIsolation: false,
      dimmedCommunities: new Set<number>(),
      isolatedCommunity: null,
      traceDirection: 'both',
    });
    // The loaded map is still right unless the hidden kinds changed or loading
    // it failed. Showing it again keeps the layout.
    const s = useStore.getState();
    if (s.visibleRootIds.size > 0 && !s.loadError &&
        sameItems(s.hiddenNodeKinds, s.seedHiddenKinds)) {
      commit({ visibleIds: s.visibleRootIds, reason: 'boot' });
      return;
    }
    await navigate(async () => {
      const g = await recomputeVisible(api);
      commit(g);
    });
  }, [api, navigate, commit, onShowMap]);

  // Keyboard shortcuts.
  useEffect(() => {
    const handler = (ev: KeyboardEvent) => {
      if (isKeyTaken(ev)) return;

      // Escape: close help overlay first, then leave the focus view.
      if (ev.key === 'Escape') {
        if (helpOpen) {
          setHelpOpen(false);
          ev.preventDefault();
        } else if (!document.querySelector('dialog[open], [role="dialog"]')) {
          onShowMap();
        }
        return;
      }

      // Help overlay toggle.
      if (ev.key === '?') {
        setHelpOpen(h => !h);
        ev.preventDefault();
        return;
      }

      if (ev.key === 'Home') { onHome(); return; }

      // Back navigation. Backspace is the natural fit (matches browser
      // behaviour) and we already early-returned for text fields above
      // so it can't intercept text editing. preventDefault() keeps
      // some browsers from also navigating the embedding window's
      // history stack on top of our own pop.
      if (ev.key === 'Backspace') {
        ev.preventDefault();
        onBack();
        return;
      }

      if (ev.key === 'm') { cycleColorMode(); return; }

      // Cycle view mode.
      if (ev.key === 'v') {
        const cur = useStore.getState().viewMode;
        const next: ViewMode = cur === '2d' ? '3d' : '2d';
        setViewMode(next);
        try { localStorage.setItem('ckg.viewMode', next); } catch { /* ignore */ }
        return;
      }

      // Cycle trace direction: incoming → both → outgoing → incoming.
      if (ev.key === 't') {
        const cur = useStore.getState().traceDirection;
        const idx = TRACE_DIR_CYCLE.indexOf(cur);
        const next = TRACE_DIR_CYCLE[(idx + 1) % TRACE_DIR_CYCLE.length];
        setTraceDirection(next);
        return;
      }

      // Zoom shortcuts act on whatever is in view.
      const view = focusViewRef.current ?? forceGraphRef.current;
      if (ev.key === '+' || ev.key === '=') {
        view?.zoomIn();
        return;
      }
      if (ev.key === '-') {
        view?.zoomOut();
        return;
      }
      if (ev.key === '0') {
        view?.zoomReset();
        return;
      }
    };
    window.addEventListener('keydown', handler);
    return () => window.removeEventListener('keydown', handler);
  }, [
    helpOpen,
    onHome, onBack, onShowMap,
    setViewMode, setTraceDirection,
  ]);

  const apiBox = useMemo(() => api, [api]);

  // Panel resize drag handler. Mouse-down on .panel-resizer captures the
  // pointer; mousemove updates panelWidth in [240, 800] (matching the
  // CSS clamp bounds); mouseup persists the final value to localStorage.
  // useRef keeps the closure reading the live width without re-binding
  // listeners on every state update.
  const onResizeStart = useCallback((e: React.MouseEvent) => {
    e.preventDefault();
    const startX = e.clientX;
    const startWidth = panelWidthRef.current;
    const onMove = (ev: MouseEvent) => {
      // Panel is on the right; dragging the handle leftward grows it.
      const dx = startX - ev.clientX;
      // Compute the viewport-aware cap on every move so window resize
      // mid-drag is respected. Reserve = nav + callflow (while it is
      // shown) + canvas_min(500). Panel cannot exceed viewport - reserve.
      const reserve = SIDENAV_WIDTH + shownCallflowWidthRef.current + 500;
      const liveMax = Math.max(240, window.innerWidth - reserve);
      const next = Math.min(liveMax, Math.max(240, startWidth + dx));
      setPanelWidth(next);
    };
    const onUp = () => {
      window.removeEventListener('mousemove', onMove);
      window.removeEventListener('mouseup', onUp);
      try {
        localStorage.setItem('ckg.panelWidth', String(panelWidthRef.current));
      } catch { /* ignore */ }
    };
    window.addEventListener('mousemove', onMove);
    window.addEventListener('mouseup', onUp);
  }, []);

  // F: frame the whole graph to the canvas on every resize. Without this
  // the camera keeps its old position even after the canvas-host column
  // has shrunk or grown — nodes drift off-centre or vanish off the right
  // edge.
  useEffect(() => {
    if (mapSize.w === 0 || mapSize.h === 0) return;
    const t = setTimeout(() => forceGraphRef.current?.zoomReset(), 120);
    return () => clearTimeout(t);
  }, [mapSize.w, mapSize.h]);

  // 4-column grid layout — each side surface (SideNav, CallFlow,
  // Panel) takes a real column so the canvas-host cell occupies
  // exactly the unoccluded middle band. That way the canvas's
  // geometric centre lines up with the visible centre and
  // force-graph's centering/zoomToFit framing don't bias into the
  // area the user can't see.
  //
  // effectivePanelWidth caps at half the viewport so an absurd
  // stored value (saved from a wide monitor) can't hog more than 50%
  // when the panel reopens on a small monitor.
  const effectivePanelWidth = Math.min(panelWidth, Math.max(240, Math.floor(windowSize.w * 0.5)));
  const callflowWidth = Math.round(
    Math.min(CALLFLOW_MAX, Math.max(CALLFLOW_MIN, windowSize.w * CALLFLOW_SHARE)));
  const spareWidth = windowSize.w - SIDENAV_WIDTH - (panelHidden ? 0 : effectivePanelWidth) - callflowWidth;
  const hasCallflow = isMapCovered && spareWidth >= MIN_FOCUS_WIDTH;
  const shownCallflowWidth = hasCallflow ? callflowWidth : 0;
  shownCallflowWidthRef.current = shownCallflowWidth;
  // Each entry maps 1:1 to col 1/2/3/4 in globals.css. Setting a col
  // to 0px collapses it without unmounting its children — panel state
  // and editor focus survive a close/reopen toggle.
  const gridTemplateColumns = [
    `${SIDENAV_WIDTH}px`,
    `${shownCallflowWidth}px`,
    'minmax(0, 1fr)',
    panelHidden ? '0px' : `${effectivePanelWidth}px`,
  ].join(' ');
  // Hold the inline template back until after hydration so SSR HTML
  // matches the first client render (CSS holds the same SSR-safe
  // default `52px 0 minmax(0, 1fr) 0` — see globals.css).
  const appStyle: React.CSSProperties | undefined = mounted
    ? { gridTemplateColumns }
    : undefined;

  return (
    <div id="app" style={appStyle}>
      <HelpOverlay open={helpOpen} onClose={() => setHelpOpen(false)} />
      {/* FirstTimeOverlay self-gates: renders nothing once dismissed.
          Mount only after api is ready so the overlay doesn't appear
          briefly on top of an empty canvas during boot. */}
      {apiBox && <FirstTimeOverlay />}
      <div className="banners">
        {stale && (
          <div className="stale-banner">
            ⚠️ Graph built from {stale.src} but src is now at {stale.cur}. Run `ckg build` to refresh.
          </div>
        )}
        {loadError && (
          <div className="load-error-banner" role="alert">
            <span>⚠️ {loadError} Press Home to load the graph again.</span>
            <button type="button" onClick={() => setLoadError(null)} aria-label="Dismiss error">✕</button>
          </div>
        )}
        {apiBox && <SymbolDeepLink api={apiBox} onPick={onSymbolLink} />}
      </div>
      {apiBox && (
        <TopBar
          api={apiBox}
          searchRef={searchRef}
          srcInfo={srcInfo}
          panelOpen={!panelHidden}
          canGoBack={historyDepth > 0}
          onTogglePanel={() => setPanelOpen(panelHidden)}
          onHome={onHome}
          onBack={onBack}
          onHelpClick={() => setHelpOpen(true)}
        />
      )}
      <SideNav onSearch={() => searchRef.current?.focus()} onFilters={showFilters} />
      {hasCallflow && <CallFlow onPick={onListPick} />}
      <div
        className={`canvas-host${viewerReady || isMapCovered ? ' viewer-ready' : ''}`}
        ref={canvasHostRef}
        data-rendered-nodes={rendered.nodes}
        data-rendered-edges={rendered.edges}
      >
        {apiBox && (
          <div className={`map-layer${isMapCovered ? ' is-covered' : ''}`}>
            <GraphCanvas
              ref={forceGraphRef}
              // force-graph defaults to the window size at construction and
              // never reacts to its parent, so the measured size is passed on.
              width={mapSize.w}
              height={mapSize.h}
              covered={isMapCovered}
              onNodeClick={onListPick}
              onRendered={setRendered}
              onEngineStop={() => {
                // Idempotent: only the first stop transitions the canvas
                // from invisible → fading-in. Later layouts leave it on.
                if (!viewerReady) setViewerReady(true);
              }}
            />
          </div>
        )}
        {apiBox && isMapCovered && (
          <FocusView
            ref={focusViewRef}
            api={apiBox}
            width={canvasSize.w - (isLegendBeside ? legendWidth : 0)}
            height={canvasSize.h}
            coveredWidth={isLegendBeside ? 0 : legendWidth}
            onKinds={onFocusKinds}
            onShowMap={onShowMap}
          />
        )}
        {!viewerReady && !isMapCovered && !loadError && <p className="map-loading" role="status">Loading map…</p>}
        {/* CanvasLegend mounts after the canvas so it overlays correctly
            in the natural DOM order. Self-gates open/closed via
            localStorage; renders nothing structural when api is still
            booting (cheap to mount unconditionally). */}
        <CanvasLegend kinds={isMapCovered ? focusKinds : rendered.kinds} onWidth={setLegendWidth} />
        {/* 계층(흐름) 레이아웃 축 라벨 — "레이아웃 = 던지는 질문"을 화면에
            명시한다. 지도가 보이는 흐름 모드에서만 표시. */}
        {layoutMode === 'dag' && !isMapCovered && (
          <div className="dag-axis-hint">
            → 호출·의존 방향 — 왼쪽: 진입점·상위 호출자 / 오른쪽: 말단
            <span className="dag-axis-sub"> (엣지 필터로 calls만 남기면 순수 호출 계층)</span>
          </div>
        )}
      </div>
      <div className={`panel${panelHidden ? ' is-closed' : ''}`}>
        {/* Resize handle on the panel's left edge. Hover paints a
            strip; drag adjusts the column width. */}
        <div
          className="panel-resizer"
          role="separator"
          aria-orientation="vertical"
          aria-label="Resize panel column"
          onMouseDown={onResizeStart}
          title="Drag to resize panel"
        />
        <NodeList onPick={onListPick} apiReady={apiBox !== null} />
        <div className="panel-body" ref={panelBodyRef}>
          {apiBox && <NodeDetail api={apiBox} />}
          <TraceControls />
          <NodeTypeFilters rootRef={nodeTypesRef} />
          <EdgeTypeFilters />
          <TicketIndex api={apiBox} />
          <RecoveryPanel api={apiBox} />
          {/* The longest section goes last, so it does not bury another one. */}
          <Legend />
        </div>
      </div>
      <BottomBar drawn={rendered} onHome={onHome} />
    </div>
  );
}
