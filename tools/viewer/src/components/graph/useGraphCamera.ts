import {
  useCallback, useEffect, useImperativeHandle, useRef,
  type ForwardedRef, type MutableRefObject,
} from 'react';
import type { GraphNode, NodeId, ViewMode } from '@/types';
import type { GraphDataset } from './useGraphData';

export interface GraphCanvasHandle {
  zoomIn: () => void;
  zoomOut: () => void;
  zoomReset: () => void;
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
// large one. New nodes have no position until their layout starts, and framing
// them would leave the 2D camera without a valid position either.
function fitCore(fg: FitGraph | null, drawnNodes: ReadonlyArray<PositionedNode>, ms: number): void {
  const nodes = drawnNodes.filter(n => typeof n.x === 'number');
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
  renderedNodeIds: ReadonlySet<NodeId>;
  graphDataRef: MutableRefObject<GraphDataset>;
}

export function useGraphCamera({
  ref,
  fgRef,
  mountKey,
  viewMode,
  layoutMode,
  renderedNodeIds,
  graphDataRef,
}: UseGraphCameraOptions): { fitAfterLayout: () => void } {
  const renderedNodeIdsRef = useRef(renderedNodeIds);
  renderedNodeIdsRef.current = renderedNodeIds;
  const fitDrawn = useCallback((ms: number) => {
    const nodes = graphDataRef.current.nodes.filter(n => renderedNodeIdsRef.current.has(n.id));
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
      controls?: () => OrbitControlsShim | undefined;
    }
    const fg = (): FGShim | null => (fgRef.current as FGShim | null) ?? null;
    const RESET_3D: Vec3 = { x: 0, y: 0, z: 600 };
    const ORIGIN: Vec3 = { x: 0, y: 0, z: 0 };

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
    };
  }, [fgRef, fitDrawn]);

  // 3D OrbitControls can throw from _onPointerUp when a pointer leaves the
  // canvas during a drag. Patch it as soon as the controls exist.
  useEffect(() => {
    if (viewMode !== '3d') return;
    type ControlsLike = {
      _onPointerUp?: (e: PointerEvent) => void;
      _onPointerUpPatched?: boolean;
      domElement?: HTMLElement | null;
      disconnect?: () => void;
      connect?: (element?: HTMLElement) => void;
    };
    type FGShim = { controls?: () => ControlsLike | undefined };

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
    return () => clearInterval(patchTimer);
  }, [viewMode, fgRef]);

  // fitAfterLayout frames the graph the first time the layout settles after a
  // mount, in 2D and 3D. The canvas is still transparent on the first load, so
  // the graph appears already framed.
  const fittedMountRef = useRef<string | null>(null);
  const fitAfterLayout = useCallback(() => {
    if (fittedMountRef.current === mountKey) return;
    if (renderedNodeIdsRef.current.size === 0) return;
    fittedMountRef.current = mountKey;
    fitDrawn(0);
  }, [mountKey, fitDrawn]);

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
