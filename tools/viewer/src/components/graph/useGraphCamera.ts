import {
  useCallback, useEffect, useImperativeHandle, useRef,
  type ForwardedRef, type MutableRefObject,
} from 'react';
import { useStore } from '@/store/store';
import type { GraphNode, NodeId, ViewMode } from '@/types';
import type { GraphDataset } from './useGraphData';

export interface GraphCanvasHandle {
  zoomIn: () => void;
  zoomOut: () => void;
  zoomReset: () => void;
  centerOnNode: (id: NodeId) => void;
}

const ZOOM_FACTOR_IN = 1.4;
const ZOOM_FACTOR_OUT = 1 / 1.4;
const ZOOM_DURATION_MS = 200;

// FIT_PADDING_PX keeps the fitted graph clear of the canvas edge.
const FIT_PADDING_PX = 40;
// Graphs up to this size are framed whole. In larger ones a few unconnected
// nodes drift far out, and framing them would shrink the rest to a dot.
const FIT_ALL_MAX_NODES = 50;
const FIT_LOW_PERCENTILE = 0.03;
const FIT_HIGH_PERCENTILE = 0.97;

type PositionedNode = GraphNode & { z?: number };
type FitGraph = {
  zoomToFit?: (ms?: number, padding?: number, filter?: (n: PositionedNode) => boolean) => void;
};

// fitCore frames the drawn nodes: all of a small graph, the dense middle of a
// large one.
function fitCore(fg: FitGraph | null, nodes: ReadonlyArray<PositionedNode>, ms: number): void {
  if (!fg?.zoomToFit || nodes.length === 0) return;
  const axes = ['x', 'y', 'z'] as const;
  const ranges = axes.map(axis => {
    const vs = nodes.map(n => n[axis]).filter((v): v is number => typeof v === 'number').sort((a, b) => a - b);
    if (vs.length === 0) return null;
    if (vs.length <= FIT_ALL_MAX_NODES) return [vs[0], vs[vs.length - 1]] as const;
    return [
      vs[Math.floor(vs.length * FIT_LOW_PERCENTILE)],
      vs[Math.floor(vs.length * FIT_HIGH_PERCENTILE)],
    ] as const;
  });
  const drawn = new Set(nodes.map(n => n.id));
  fg.zoomToFit(ms, FIT_PADDING_PX, n => drawn.has(n.id) && axes.every((axis, i) => {
    const range = ranges[i];
    const v = n[axis];
    return !range || typeof v !== 'number' || (v >= range[0] && v <= range[1]);
  }));
}

interface UseGraphCameraOptions {
  ref: ForwardedRef<GraphCanvasHandle>;
  fgRef: MutableRefObject<unknown>;
  // mountKey changes whenever the ForceGraph component is mounted anew, which
  // resets its camera.
  mountKey: string;
  viewMode: ViewMode;
  layoutMode: 'force' | 'dag';
  anchorId: NodeId | null;
  focusDistance: Map<NodeId, number>;
  renderedNodeIds: ReadonlySet<NodeId>;
  graphDataRef: MutableRefObject<GraphDataset | null>;
  nodeByIdRef: MutableRefObject<Map<NodeId, GraphNode>>;
}

export function useGraphCamera({
  ref,
  fgRef,
  mountKey,
  viewMode,
  layoutMode,
  anchorId,
  focusDistance,
  renderedNodeIds,
  graphDataRef,
  nodeByIdRef,
}: UseGraphCameraOptions): { fitAfterLayout: () => void } {
  const renderedNodeIdsRef = useRef(renderedNodeIds);
  renderedNodeIdsRef.current = renderedNodeIds;
  const fitDrawn = useCallback((ms: number) => {
    const nodes = (graphDataRef.current?.nodes ?? []).filter(n => renderedNodeIdsRef.current.has(n.id));
    fitCore(fgRef.current as FitGraph | null, nodes, ms);
  }, [fgRef, graphDataRef]);

  const viewModeRef = useRef<ViewMode>(viewMode);
  viewModeRef.current = viewMode;

  useImperativeHandle(ref, () => {
    type Vec3 = { x: number; y: number; z: number };
    interface OrbitControlsShim {
      target: { set: (x: number, y: number, z: number) => void; x?: number; y?: number; z?: number };
      update: () => void;
    }
    interface FGShim {
      zoom?: (factor: number, duration?: number) => void;
      zoomToFit?: (duration?: number) => void;
      cameraPosition?: (pos?: Vec3, lookAt?: Vec3, duration?: number) => Vec3 | void;
      centerAt?: (x?: number, y?: number, durationMs?: number) => void;
      controls?: () => OrbitControlsShim | undefined;
    }
    const fg = (): FGShim | null => (fgRef.current as FGShim | null) ?? null;
    const RESET_3D: Vec3 = { x: 0, y: 0, z: 600 };
    const ORIGIN: Vec3 = { x: 0, y: 0, z: 0 };
    const CENTER_DURATION_MS = 400;
    const DOLLY_FACTOR = 0.6;

    const zoom3D = (factor: number) => {
      const f = fg();
      if (!f?.cameraPosition) return;
      const cur = f.cameraPosition() as Vec3 | undefined;
      if (!cur) return;
      const dist = Math.sqrt(cur.x ** 2 + cur.y ** 2 + cur.z ** 2);
      if (dist === 0) {
        f.cameraPosition({ x: 0, y: 0, z: RESET_3D.z / factor }, ORIGIN, ZOOM_DURATION_MS);
        return;
      }
      const newDist = dist / factor;
      f.cameraPosition(
        { x: (cur.x / dist) * newDist, y: (cur.y / dist) * newDist, z: (cur.z / dist) * newDist },
        ORIGIN,
        ZOOM_DURATION_MS,
      );
    };

    return {
      zoomIn() {
        if (viewModeRef.current === '2d') fg()?.zoom?.(ZOOM_FACTOR_IN, ZOOM_DURATION_MS);
        else zoom3D(ZOOM_FACTOR_IN);
      },
      zoomOut() {
        if (viewModeRef.current === '2d') fg()?.zoom?.(ZOOM_FACTOR_OUT, ZOOM_DURATION_MS);
        else zoom3D(ZOOM_FACTOR_OUT);
      },
      zoomReset() {
        fitDrawn(ZOOM_DURATION_MS);
        if (viewModeRef.current === '3d') {
          const ctrls = fg()?.controls?.();
          if (ctrls) { ctrls.target.set(0, 0, 0); ctrls.update(); }
        }
      },
      centerOnNode(id: NodeId) {
        const data = graphDataRef.current;
        if (!data) return;
        const n = data.nodes.find(x => x.id === id);
        if (!n) return;
        const f = fg();
        if (!f) return;
        if (viewModeRef.current === '2d') {
          if (typeof n.x === 'number' && typeof n.y === 'number') {
            f.centerAt?.(n.x, n.y, CENTER_DURATION_MS);
          }
        } else {
          const nz = (n as GraphNode & { z?: number }).z ?? 0;
          if (typeof n.x !== 'number' || typeof n.y !== 'number') return;
          const cur = f.cameraPosition?.() as Vec3 | undefined;
          const dist = cur
            ? Math.sqrt(cur.x ** 2 + cur.y ** 2 + cur.z ** 2) || RESET_3D.z
            : RESET_3D.z;
          const newDist = dist * DOLLY_FACTOR;
          f.cameraPosition?.(
            { x: n.x, y: n.y, z: nz + newDist },
            { x: n.x, y: n.y, z: nz },
            CENTER_DURATION_MS,
          );
          const ctrls = f.controls?.();
          if (ctrls) { ctrls.target.set(n.x, n.y, nz); ctrls.update(); }
        }
      },
    };
  }, [fgRef, graphDataRef, fitDrawn]);

  // 3D OrbitControls defensive _onPointerUp patch + per-frame target follow
  // while a node is selected (rAF loop stops itself when selection clears).
  useEffect(() => {
    if (viewMode !== '3d') return;
    type Vec3Like = {
      set: (x: number, y: number, z: number) => void;
      x?: number; y?: number; z?: number;
    };
    type ControlsLike = {
      target?: Vec3Like;
      update?: () => void;
      _onPointerUp?: (e: PointerEvent) => void;
      _onPointerUpPatched?: boolean;
      domElement?: HTMLElement | null;
      disconnect?: () => void;
      connect?: (element?: HTMLElement) => void;
    };
    type FGShim = { controls?: () => ControlsLike | undefined };

    let rafId = 0;
    let running = false;
    let dragging = false;
    const onDown = () => { dragging = true; };
    const onUp = () => { dragging = false; };
    window.addEventListener('mousedown', onDown);
    window.addEventListener('mouseup', onUp);

    const patchTimer = setInterval(() => {
      const fg = fgRef.current as FGShim | null;
      const ctrls = fg?.controls?.();
      if (!ctrls) return;
      if (!ctrls._onPointerUpPatched && ctrls._onPointerUp && ctrls.disconnect && ctrls.connect && ctrls.domElement) {
        const original = ctrls._onPointerUp;
        const el = ctrls.domElement;
        ctrls.disconnect();
        ctrls._onPointerUp = (e: PointerEvent) => {
          try { original.call(ctrls, e); } catch { /* OrbitControls _pointerPositions race */ }
        };
        ctrls.connect(el);
        ctrls._onPointerUpPatched = true;
      }
      if (ctrls._onPointerUpPatched) clearInterval(patchTimer);
    }, 100);

    const tick = () => {
      const sel = useStore.getState().selectedId;
      if (!sel) { running = false; return; }
      rafId = requestAnimationFrame(tick);
      if (dragging) return;
      const fg = fgRef.current as FGShim | null;
      const ctrls = fg?.controls?.();
      const t = ctrls?.target;
      if (!t) return;
      const n = nodeByIdRef.current.get(sel) as (GraphNode & { z?: number }) | undefined;
      if (!n || typeof n.x !== 'number' || typeof n.y !== 'number') return;
      const tx = n.x, ty = n.y, tz = n.z ?? 0;
      const ctx = t.x ?? 0, cty = t.y ?? 0, ctz = t.z ?? 0;
      if (Math.abs(ctx - tx) > 0.5 || Math.abs(cty - ty) > 0.5 || Math.abs(ctz - tz) > 0.5) {
        t.set(tx, ty, tz);
        ctrls.update?.();
      }
    };
    const start = () => {
      if (running) return;
      running = true;
      rafId = requestAnimationFrame(tick);
    };
    if (useStore.getState().selectedId) start();
    const unsub = useStore.subscribe(s => s.selectedId, sel => { if (sel) start(); });
    return () => {
      running = false;
      cancelAnimationFrame(rafId);
      clearInterval(patchTimer);
      unsub();
      window.removeEventListener('mousedown', onDown);
      window.removeEventListener('mouseup', onUp);
    };
  }, [viewMode, fgRef, nodeByIdRef]);

  // fitAfterLayout frames the graph the first time the layout settles after a
  // mount, in 2D and 3D. The canvas is still transparent on the first load, so
  // the graph appears already framed. A selected node keeps its own framing.
  const fittedMountRef = useRef<string | null>(null);
  const fitAfterLayout = useCallback(() => {
    if (fittedMountRef.current === mountKey) return;
    if (renderedNodeIdsRef.current.size === 0) return;
    fittedMountRef.current = mountKey;
    if (!useStore.getState().selectedId) fitDrawn(0);
  }, [mountKey, fitDrawn]);

  // Focus-fit: frame the remaining focus subgraph in 2D and 3D modes.
  useEffect(() => {
    if (anchorId) return;
    if (focusDistance.size === 0) return;
    const id = setTimeout(() => {
      type FGFit = {
        zoomToFit?: (ms?: number, padding?: number, filter?: (n: GraphNode) => boolean) => void;
      };
      (fgRef.current as FGFit | null)?.zoomToFit?.(500, 90, n => focusDistance.has(n.id));
    }, 350);
    return () => clearTimeout(id);
  }, [focusDistance, anchorId, fgRef]);

  // Re-frame dense 3~97th percentile core when toggling between force and DAG layouts.
  const layoutFitSkipRef = useRef(true);
  useEffect(() => {
    if (layoutFitSkipRef.current) { layoutFitSkipRef.current = false; return; }
    type Vec3 = { x: number; y: number; z: number };
    type FGCamera = { cameraPosition?: (pos?: Vec3, lookAt?: Vec3, ms?: number) => void };
    const fit = () => fitDrawn(500);
    const timers: ReturnType<typeof setTimeout>[] = [];
    if (layoutMode === 'dag') {
      timers.push(setTimeout(() => {
        (fgRef.current as FGCamera | null)?.cameraPosition?.(
          { x: 0, y: 0, z: 900 }, { x: 0, y: 0, z: 0 }, 300);
      }, 1100));
      timers.push(setTimeout(fit, 1800));
      timers.push(setTimeout(fit, 3400));
    } else {
      timers.push(setTimeout(fit, 1500));
      timers.push(setTimeout(fit, 3200));
    }
    return () => timers.forEach(clearTimeout);
  }, [layoutMode, fgRef, fitDrawn]);

  return { fitAfterLayout };
}
