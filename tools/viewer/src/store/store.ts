import { create } from 'zustand';
import { subscribeWithSelector } from 'zustand/middleware';
import type {
  CommitGraph, GraphEdge, GraphNode, NodeId, ColorMode, ViewMode, TraceDirection,
} from '@/types';
import { DEFAULT_EDGE_TYPES, type GraphGroupSpec } from '@/lib/edges';
import type { Side } from '@/lib/focusGraph';
import { DEFAULT_HIDDEN_KINDS } from '@/lib/nodeKinds';
import { centerOf, pick, startWalk, stepTo, type Walk } from '@/lib/walk';

// HistorySnapshot is what "go back" restores: the walk through the focus view,
// or the map when it is null. Filters, search and view settings are preferences
// and survive navigation, like in a browser.
export interface HistorySnapshot {
  walk: Walk | null;
  selectedId: NodeId | null;
}

// SearchResults keeps the hits together with the query that produced them, so
// that a message about a search never names a query still being typed.
export interface SearchResults {
  query: string;
  nodes: GraphNode[];
}

const HISTORY_MAX = 20;

interface State {
  // Read-only data caches.
  nodes: Map<NodeId, GraphNode>;
  edges: GraphEdge[];
  edgesBySrc: Map<NodeId, GraphEdge[]>;
  edgesByDst: Map<NodeId, GraphEdge[]>;
  // edgesLoaded names the nodes whose edges were all requested and received.
  // Other nodes may still have edges here that they share with a loaded one.
  edgesLoaded: ReadonlySet<NodeId>;

  // Render-driving state. These two are the *commit* surface — they change
  // together via store.commit() and the canvas listens to both.
  visibleIds: Set<NodeId>;
  lastCommitReason: CommitGraph['reason'];

  // visibleRootIds is the "non-search" base — i.e. what visibleIds was the
  // last time the map was loaded. Search results are unioned ON TOP of this
  // set, so each new search REPLACES the previous search additions instead of
  // accumulating them, and clearing search reverts to this snapshot.
  visibleRootIds: Set<NodeId>;

  // UX state.
  selectedId: NodeId | null;
  // searchResults is null when no search is active, and has no nodes when the
  // search found nothing.
  searchResults: SearchResults | null;
  searchQuery: string;
  // searchHighlightIds: live as-you-type match set (projector-style).
  // Every keystroke updates it from a client-side substring match over
  // the loaded nodes; the canvas tints these reddish WITHOUT changing
  // the view (no visibleIds commit). Cleared when the query empties.
  searchHighlightIds: Set<NodeId>;
  // layoutMode: "레이아웃 = 데이터에 던지는 질문" 전환.
  //   force — 군집 구조 (무엇끼리 뭉치나; 기본)
  //   dag   — 호출·의존 흐름 (무엇이 무엇을 부르나; 좌→우 계층)
  layoutMode: 'force' | 'dag';
  // walk is the state of the focus view, null while the map is shown.
  // anchorId is the node in its middle.
  walk: Walk | null;
  anchorId: NodeId | null;
  // markedId is the last selected node. The map draws a ring around it.
  markedId: NodeId | null;

  // Visual prefs (persisted in localStorage by the components that own them).
  viewMode: ViewMode;
  colorMode: ColorMode;
  fontSize: number;
  edgeTypeWhitelist: Set<string>;
  // hiddenNodeKinds: node kinds the user does not want to see, persisted by
  // the setters below. It stores the hidden kinds, not the shown ones, so a
  // kind the viewer has never heard of is visible.
  hiddenNodeKinds: ReadonlySet<string>;
  // seedHiddenKinds: the hidden kinds the last boot seed was fetched without.
  // Showing one of them again needs a new seed; any other toggle is a pure
  // render filter.
  seedHiddenKinds: ReadonlySet<string>;
  // loadError: message of the last failed graph request, shown as a banner
  // until the next reload of the view or until the user dismisses it.
  loadError: string | null;
  // graphModeIsolation: when true, GraphPillStrip pill clicks REPLACE the
  // whitelist with just that group's edges (single-graph view) instead of
  // bulk-toggling the group on/off. Used to study one CKS axis (e.g. G4
  // concurrency) in isolation when the dense G1/G3 layers would otherwise
  // dominate the canvas. Persisted via localStorage in EdgeTypeFilters.
  graphModeIsolation: boolean;
  dimmedCommunities: Set<number>;
  isolatedCommunity: number | null;
  // historyStack: rolling LIFO of navigation snapshots. pushHistory
  // appends; popHistory removes + returns the top. Capped at HISTORY_MAX
  // so heavy explorers don't accumulate unbounded state. The TopBar
  // back button gates on `historyStack.length === 0`.
  historyStack: HistorySnapshot[];

  // First-time UX overlay. firstTimeSeen flips to true once the user
  // dismisses the overlay; persisted via localStorage so subsequent
  // visits don't show it again. App.tsx renders FirstTimeOverlay only
  // when api is ready AND firstTimeSeen is false.
  firstTimeSeen: boolean;

  // selectedIssueID: when non-null, TicketIndex auto-expands the
  // panel, opens the matching row, kicks off /api/evidence?issue_id=…,
  // and scrolls the row into view. Wired up by NodeDetail's H4 issue
  // pills so the operator can jump from "this function changed in a
  // hunk citing GH-66" → "show me GH-66's full footprint" without
  // hunting in the side panel. Cleared by TicketIndex once the
  // navigation completes (so a second click on the same pill re-fires).
  selectedIssueID: string | null;

  // Trace controls.
  traceDirection: TraceDirection;

  // excludeTests: when true (default), test-code nodes (file_path
  // matches isTestPath) are filtered out of the boot seed and any
  // visibility recomputation. TopBar exposes a toggle button so users
  // can flip it without re-opening the filter panel. Persisted via
  // localStorage ('ckg.excludeTests') so a user who turned tests ON
  // doesn't have to do it every session.
  //
  // Lives in store (not in App.tsx state) because both the data layer
  // (lib/depth.recomputeVisible reads it during boot) and the UI layer
  // (TopBar button reflects + writes it) need to stay in lockstep
  // without prop-drilling.
  excludeTests: boolean;

  // nodeLimit: maximum nodes the boot seed requests from the backend
  // (top-N by PageRank). Lower values run smoothly on constrained
  // hardware (laptops, low-power machines); higher values surface more
  // of the architecture at the cost of force-simulation cooldown time.
  // Range UI-bounded to [500, 10000]. Persisted via localStorage.
  nodeLimit: number;

  // Perf meter.
  lastRenderMs: number;

  // Total edge count per edge type across the WHOLE graph (not just
  // visibleIds). Boot fetches this once via /api/edges/counts. Powers
  // the EdgeFilters per-pill axis-weight badges so users can see
  // "G4 has 19 edges total" without manually toggling and counting.
  // Empty object until boot completes (renderers must tolerate that).
  edgeCountsByType: Record<string, number>;

  // ── actions ──────────────────────────────────────────────────────────
  loadNodes: (arr: GraphNode[]) => void;
  // addEdges also records the nodes whose edges are now complete.
  addEdges: (arr: GraphEdge[], completeFor?: ReadonlyArray<NodeId>) => number;
  edgesIncidentTo: (id: NodeId) => GraphEdge[];

  // commit() is the single render trigger. Callers build their entire
  // visible/focus state outside the store, then push it once. Multiple
  // commits inside one animation frame are coalesced into the last one
  // (RAF gating, see implementation).
  commit: (graph: CommitGraph) => void;

  setSearchResults: (rs: SearchResults | null) => void;
  setSearchQuery: (q: string) => void;
  setSearchHighlightIds: (ids: Set<NodeId>) => void;
  setLayoutMode: (m: 'force' | 'dag') => void;
  // selectNode opens the focus view on a node. Every way to select one, on the
  // map or in a list, goes through it.
  selectNode: (id: NodeId) => void;
  // walkTo moves the focus view to a neighbor of the node in the middle.
  walkTo: (side: Side, id: NodeId) => void;
  highlightNeighbor: (side: Side, id: NodeId) => void;
  // showMap leaves the focus view and keeps the node selected.
  showMap: () => void;
  // clearSelection leaves the focus view with no node selected and no ring on
  // the map. Back returns to the view it left, as after showMap.
  clearSelection: () => void;
  setViewMode: (m: ViewMode) => void;
  setColorMode: (m: ColorMode) => void;
  setFontSize: (n: number) => void;
  toggleEdgeType: (t: string) => void;
  setEdgeTypeWhitelistBulk: (edgeTypes: ReadonlyArray<string>, on: boolean) => void;
  // setEdgeTypeWhitelistOnlyGroup REPLACES the whitelist with the given
  // group's edges. Used by GraphPillStrip when graphModeIsolation is on
  // so the user can switch between G1..G6 axes without having to first
  // turn the previously-active group off.
  setEdgeTypeWhitelistOnlyGroup: (group: GraphGroupSpec) => void;
  setGraphModeIsolation: (on: boolean) => void;
  setFirstTimeSeen: (v: boolean) => void;
  setEdgeCountsByType: (m: Record<string, number>) => void;
  toggleDimCommunity: (c: number) => void;
  setIsolatedCommunity: (c: number | null) => void;
  // setNodeKindsHidden hides or shows node kinds in a single update.
  setNodeKindsHidden: (kinds: ReadonlyArray<string>, hidden: boolean) => void;
  setSeedHiddenKinds: (kinds: ReadonlySet<string>) => void;
  setLoadError: (message: string | null) => void;
  // goBack returns to the view before the last selection.
  goBack: () => void;
  setTraceDirection: (d: TraceDirection) => void;
  setExcludeTests: (v: boolean) => void;
  setNodeLimit: (n: number) => void;
  setLastRenderMs: (n: number) => void;
  setSelectedIssueID: (id: string | null) => void;
  // hydrateFromStorage applies persisted preferences (graphModeIsolation,
  // firstTimeSeen, hiddenNodeKinds) onto the store. Called by App on
  // mount; the store's create() initialiser uses SSR-safe defaults so
  // build-time render and the client's first render agree on shape,
  // and only the post-hydrate values diverge — by then React has
  // committed the static markup and we can mutate state freely.
  hydrateFromStorage: () => void;
}

// viewOf is the part of the state that belongs to one focused node.
const viewOf = (walk: Walk): Partial<State> => ({
  walk,
  anchorId: centerOf(walk),
  selectedId: centerOf(walk),
  markedId: centerOf(walk),
});

// withHistory returns the history with the current view on top.
const withHistory = ({ walk, selectedId, historyStack }: State): HistorySnapshot[] =>
  [...historyStack, { walk, selectedId }].slice(-HISTORY_MAX);

let pending: CommitGraph | null = null;
let raf: number | null = null;

// readGraphMode / readFirstTimeSeen / readHiddenNodeKinds read the
// stored preference from localStorage. Used by hydrateFromStorage()
// AFTER the React tree commits — calling them inside the zustand
// create() initialiser would diverge the SSR snapshot from the
// client's first render and trigger React #418.
//
// All three default to the "neutral" branch on missing/corrupt storage:
//   - graphModeIsolation defaults OFF so first-time users see the
//     classic per-edge-type filter behaviour.
//   - firstTimeSeen defaults TRUE so returning users (the common case)
//     see no overlay flash; first-time users have no stored value, so
//     hydrateFromStorage's `=== '1'` check leaves it TRUE, then the
//     boot-time check in App.tsx flips it to FALSE if it was never set.
//     (See App's first-time gate for the full handshake.)
//   - hiddenNodeKinds defaults to DEFAULT_HIDDEN_KINDS.
const readGraphMode = (): boolean => {
  if (typeof localStorage === 'undefined') return false;
  try { return localStorage.getItem('ckg.graphMode') === '1'; }
  catch { return false; }
};
const readFirstTimeSeen = (): boolean | null => {
  if (typeof localStorage === 'undefined') return null;
  try {
    const raw = localStorage.getItem('ckg.firstTimeSeen');
    if (raw == null) return null;
    return raw === '1';
  } catch { return null; }
};

// HIDDEN_KINDS_KEY is versioned: the former 'ckg.nodeTypeWhitelist' listed the
// shown types under names the API no longer sends, and honouring it would hide
// every node.
const HIDDEN_KINDS_KEY = 'ckg.hiddenNodeKinds.v1';
const readHiddenNodeKinds = (): Set<string> | null => {
  if (typeof localStorage === 'undefined') return null;
  try {
    const raw = localStorage.getItem(HIDDEN_KINDS_KEY);
    if (raw) {
      const arr = JSON.parse(raw);
      if (Array.isArray(arr)) {
        return new Set(arr.filter((x): x is string => typeof x === 'string'));
      }
    }
  } catch { /* localStorage may be blocked or stored payload corrupt */ }
  return null;
};

// Persist on every change so the next session boots with the user's choices
// applied. Failures are silent — localStorage being blocked is a degraded but
// non-fatal mode.
const persistHiddenNodeKinds = (s: ReadonlySet<string>): void => {
  if (typeof localStorage === 'undefined') return;
  try { localStorage.setItem(HIDDEN_KINDS_KEY, JSON.stringify([...s])); }
  catch { /* ignore */ }
};

export const useStore = create<State>()(subscribeWithSelector((set, get) => ({
  nodes: new Map(),
  edges: [],
  edgesBySrc: new Map(),
  edgesByDst: new Map(),
  edgesLoaded: new Set(),
  visibleIds: new Set(),
  lastCommitReason: 'boot',
  visibleRootIds: new Set(),
  selectedId: null,
  searchResults: null,
  searchQuery: '',
  searchHighlightIds: new Set(),
  layoutMode: 'force',
  walk: null,
  anchorId: null,
  markedId: null,
  viewMode: '3d',
  // 'type' default: real indexes are often single-language, which made
  // the old 'lang' default paint every node the same colour. Type-based
  // colour is the mode where the per-type shapes actually read.
  colorMode: 'type',
  fontSize: 1.0,
  edgeTypeWhitelist: new Set(DEFAULT_EDGE_TYPES),
  // The three slots below are SSR-safe defaults; the real values get
  // applied by hydrateFromStorage() after React commits the static
  // markup. Initialising them from localStorage at create()-time would
  // diverge build-time HTML from the client's first render and trigger
  // React #418 (text/attribute hydration mismatch).
  hiddenNodeKinds: new Set(DEFAULT_HIDDEN_KINDS),
  graphModeIsolation: false,
  firstTimeSeen: true,
  dimmedCommunities: new Set(),
  isolatedCommunity: null,
  historyStack: [],
  traceDirection: 'both',
  // excludeTests default TRUE matches user intent ("test 코드를 제외하고
  // 보여지는 기능이 필요해"). Hydrated from localStorage post-mount via
  // hydrateFromStorage; SSR snapshot uses the default to keep React #418
  // safe.
  excludeTests: true,
  // nodeLimit default 5000 — notebook-friendly. Hydrated from
  // localStorage post-mount. The UI restricts user-selectable values
  // to {500, 1000, 2000, 5000, 10000}; the store accepts any positive
  // integer for forward compatibility (e.g. a future "custom" input).
  nodeLimit: 5000,
  lastRenderMs: 0,
  edgeCountsByType: {},
  selectedIssueID: null,
  seedHiddenKinds: new Set(),
  loadError: null,

  loadNodes: (arr) => {
    if (!Array.isArray(arr) || arr.length === 0) return;
    const next = new Map(get().nodes);
    for (const n of arr) {
      if (!n || !n.id) continue;
      // A known node keeps its object: the canvas stores the position on it,
      // and loaded edges point at it. A new object would make the node jump
      // and leave its edges behind.
      const known = next.get(n.id);
      if (known) Object.assign(known, n);
      else next.set(n.id, n);
    }
    set({ nodes: next });
  },

  addEdges: (arr, completeFor = []) => {
    if (!Array.isArray(arr)) return 0;
    const { edges, edgesBySrc, edgesByDst, edgesLoaded } = get();
    let added = 0;
    const nextEdges = edges;            // append in place; we replace refs at end
    const nextBySrc = edgesBySrc;
    const nextByDst = edgesByDst;
    for (const e of arr) {
      if (!e || !e.src || !e.dst) continue;
      const fromList = nextBySrc.get(e.src);
      if (fromList && fromList.some(x => x.dst === e.dst && x.type === e.type)) continue;
      nextEdges.push(e);
      added++;
      if (fromList) fromList.push(e);
      else nextBySrc.set(e.src, [e]);
      const toList = nextByDst.get(e.dst);
      if (toList) toList.push(e);
      else nextByDst.set(e.dst, [e]);
    }
    if (added || completeFor.length > 0) {
      // P5: trigger re-derivation by replacing the INDEX refs only.
      // `edges` is already appended in place above — the old
      // `edges.slice()` re-copied the whole array on every call, which
      // made multi-batch boots quadratic in edge count, and nothing
      // subscribes to `edges` identity (GraphCanvas derives links from
      // edgesBySrc; NodeDetail reads the maps). The shallow Map copies
      // stay: they are what notifies subscribers (NodeDetail,
      // GraphCanvas.fullData) that new edges landed.
      set({
        edges: nextEdges,
        edgesBySrc: new Map(nextBySrc),
        edgesByDst: new Map(nextByDst),
        edgesLoaded: new Set([...edgesLoaded, ...completeFor]),
      });
    }
    return added;
  },

  edgesIncidentTo: (id) => {
    const { edgesBySrc, edgesByDst } = get();
    return (edgesBySrc.get(id) ?? []).concat(edgesByDst.get(id) ?? []);
  },

  commit: (graph) => {
    pending = graph;
    if (raf != null) return;
    raf = requestAnimationFrame(() => {
      raf = null;
      const g = pending;
      pending = null;
      if (!g) return;
      // Track the "root" view (everything except search additions) so
      // SearchBox can union onto a stable base instead of unioning onto
      // the previous union, which would grow with every query. Filter
      // commits also leave the root snapshot alone: the user is just
      // re-rendering.
      const patch: Partial<State> = {
        visibleIds: g.visibleIds,
        lastCommitReason: g.reason,
      };
      if (g.reason !== 'search-pick' && g.reason !== 'filter') {
        patch.visibleRootIds = g.visibleIds;
      }
      set(patch);
    });
  },

  setSearchResults: (rs) => set({ searchResults: rs }),
  setSearchQuery: (q) => set({ searchQuery: q }),
  setSearchHighlightIds: (ids) => set({ searchHighlightIds: ids }),
  setLayoutMode: (m) => set({ layoutMode: m }),
  selectNode: (id) => {
    const s = get();
    if (s.anchorId === id) return;
    set({ historyStack: withHistory(s), ...viewOf(startWalk(id)) });
  },
  walkTo: (side, id) => {
    const s = get();
    if (!s.walk) return;
    set({ historyStack: withHistory(s), ...viewOf(stepTo(s.walk, side, id)) });
  },
  highlightNeighbor: (side, id) => {
    const { walk } = get();
    if (walk) set({ walk: pick(walk, side, id) });
  },
  showMap: () => {
    const s = get();
    if (s.walk) set({ historyStack: withHistory(s), walk: null, anchorId: null });
  },
  clearSelection: () => {
    get().showMap();
    set({ selectedId: null, markedId: null });
  },
  setViewMode: (m) => set({ viewMode: m }),
  setColorMode: (m) => set({ colorMode: m }),
  setFontSize: (n) => set({ fontSize: n }),
  toggleEdgeType: (t) => {
    const next = new Set(get().edgeTypeWhitelist);
    if (next.has(t)) next.delete(t); else next.add(t);
    set({ edgeTypeWhitelist: next });
  },
  setEdgeTypeWhitelistBulk: (edgeTypes, on) => {
    const next = new Set(get().edgeTypeWhitelist);
    if (on) for (const t of edgeTypes) next.add(t);
    else    for (const t of edgeTypes) next.delete(t);
    set({ edgeTypeWhitelist: next });
  },
  setEdgeTypeWhitelistOnlyGroup: (group) => {
    set({ edgeTypeWhitelist: new Set(group.edges) });
  },
  setGraphModeIsolation: (on) => set({ graphModeIsolation: on }),
  setFirstTimeSeen: (v) => set({ firstTimeSeen: v }),
  setEdgeCountsByType: (m) => set({ edgeCountsByType: m }),
  toggleDimCommunity: (c) => {
    const next = new Set(get().dimmedCommunities);
    if (next.has(c)) next.delete(c); else next.add(c);
    set({ dimmedCommunities: next });
  },
  setIsolatedCommunity: (c) => set({ isolatedCommunity: c }),
  setNodeKindsHidden: (kinds, hidden) => {
    const next = new Set(get().hiddenNodeKinds);
    if (hidden) for (const k of kinds) next.add(k);
    else        for (const k of kinds) next.delete(k);
    persistHiddenNodeKinds(next);
    set({ hiddenNodeKinds: next });
  },
  setSeedHiddenKinds: (kinds) => set({ seedHiddenKinds: kinds }),
  setLoadError: (message) => set({ loadError: message }),
  goBack: () => {
    const { historyStack } = get();
    const last = historyStack[historyStack.length - 1];
    if (!last) return;
    set({
      historyStack: historyStack.slice(0, -1),
      ...(last.walk ? viewOf({ ...last.walk, arrived: null })
        : { walk: null, anchorId: null, selectedId: last.selectedId }),
    });
  },
  setTraceDirection: (d) => set({ traceDirection: d }),
  setExcludeTests: (v) => {
    set({ excludeTests: v });
    if (typeof localStorage !== 'undefined') {
      try { localStorage.setItem('ckg.excludeTests', v ? '1' : '0'); }
      catch { /* ignore */ }
    }
  },
  setNodeLimit: (n) => {
    // Clamp to a safe range so a stale localStorage value (or a future
    // UI bug) can't ask the backend for a million nodes. Lower bound
    // 100 keeps the graph non-trivial; upper bound 100000 matches the
    // backend's /api/nodes/top hard cap.
    const clamped = Math.max(100, Math.min(100000, Math.floor(n)));
    set({ nodeLimit: clamped });
    if (typeof localStorage !== 'undefined') {
      try { localStorage.setItem('ckg.nodeLimit', String(clamped)); }
      catch { /* ignore */ }
    }
  },
  setLastRenderMs: (n) => set({ lastRenderMs: n }),
  setSelectedIssueID: (id) => set({ selectedIssueID: id }),
  hydrateFromStorage: () => {
    const patch: Partial<State> = {};
    patch.graphModeIsolation = readGraphMode();
    const seen = readFirstTimeSeen();
    if (seen !== null) {
      // Returning user (or anyone who explicitly cleared the overlay).
      patch.firstTimeSeen = seen;
    } else {
      // First-time visitor: no stored value yet. Drop the overlay
      // flag so FirstTimeOverlay renders one frame after hydration.
      patch.firstTimeSeen = false;
    }
    const hidden = readHiddenNodeKinds();
    if (hidden !== null) patch.hiddenNodeKinds = hidden;
    if (typeof localStorage !== 'undefined') {
      try {
        const raw = localStorage.getItem('ckg.excludeTests');
        // Only flip when explicitly stored. Missing key → keep default
        // (true) so first-time users get the test-free view.
        if (raw === '0') patch.excludeTests = false;
        else if (raw === '1') patch.excludeTests = true;
      } catch { /* ignore */ }
      try {
        const raw = localStorage.getItem('ckg.nodeLimit');
        if (raw) {
          const n = parseInt(raw, 10);
          if (Number.isFinite(n) && n > 0) {
            patch.nodeLimit = Math.max(100, Math.min(100000, n));
          }
        }
      } catch { /* ignore */ }
    }
    set(patch);
  },
})));
