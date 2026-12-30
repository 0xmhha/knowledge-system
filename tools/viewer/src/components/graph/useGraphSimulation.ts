import { useEffect, useRef, type MutableRefObject } from 'react';
import { useStore } from '@/store/store';
import { paintMesh, paintedColor } from '@/lib/encoding';
import type { CanvasText } from '@/lib/useTextSize';
import type { CanvasTheme } from '@/lib/useTheme';
import type { ColorMode, NodeId, ViewMode } from '@/types';

interface UseGraphSimulationOptions {
  fgRef: MutableRefObject<unknown>;
  viewMode: ViewMode;
  colorMode: ColorMode;
  theme: CanvasTheme;
  text: CanvasText;
  layoutMode: 'force' | 'dag';
  nodeCount: number;
  searchHighlightIds: Set<NodeId>;
  meshIndex: Map<NodeId, import('three').Mesh>;
}

export function useGraphSimulation({
  fgRef,
  viewMode,
  colorMode,
  theme,
  text,
  layoutMode,
  nodeCount,
  searchHighlightIds,
  meshIndex,
}: UseGraphSimulationOptions): void {
  // Force tuning — runs once per mount/remount as soon as fg.d3Force is callable.
  const forceTunedRef = useRef(false);
  useEffect(() => {
    forceTunedRef.current = false;
  }, [viewMode, colorMode]);
  useEffect(() => {
    if (forceTunedRef.current) return;
    if (nodeCount === 0) return;
    type D3Force = { strength?: (n: number) => D3Force; distance?: (n: number) => D3Force };
    type FGForce = { d3Force?: (name: string, fn?: unknown) => D3Force | undefined };
    let attempts = 0;
    const tick = setInterval(() => {
      attempts++;
      const fg = fgRef.current as FGForce | null;
      if (!fg?.d3Force) {
        if (attempts > 40) clearInterval(tick);
        return;
      }
      try {
        fg.d3Force('charge')?.strength?.(-120);
        fg.d3Force('link')?.distance?.(80);
        forceTunedRef.current = true;
      } catch { /* fall through, library version mismatch */ }
      clearInterval(tick);
    }, 50);
    return () => clearInterval(tick);
  }, [nodeCount, viewMode, fgRef]);

  // DAG mode y/z compaction forces to prevent vertical outlier blow-up.
  useEffect(() => {
    type ForceFn = ((alpha: number) => void) & { initialize?: (nodes: unknown[]) => void };
    type FGForce = { d3Force?: (name: string, fn?: ForceFn | null) => unknown };
    let attempts = 0;
    const timer = setInterval(() => {
      attempts++;
      const fg = fgRef.current as FGForce | null;
      if (!fg?.d3Force) {
        if (attempts > 40) clearInterval(timer);
        return;
      }
      if (layoutMode === 'dag') {
        const compact = (axis: 'y' | 'z'): ForceFn => {
          let ns: Array<Record<string, number | undefined>> = [];
          const f = ((alpha: number) => {
            const vKey = 'v' + axis;
            for (const n of ns) {
              const p = n[axis];
              if (typeof p === 'number') n[vKey] = (n[vKey] ?? 0) - p * 0.08 * alpha;
            }
          }) as ForceFn;
          f.initialize = nodes => { ns = nodes as Array<Record<string, number | undefined>>; };
          return f;
        };
        fg.d3Force('compactY', compact('y'));
        fg.d3Force('compactZ', compact('z'));
      } else {
        fg.d3Force('compactY', null);
        fg.d3Force('compactZ', null);
      }
      clearInterval(timer);
    }, 50);
    return () => clearInterval(timer);
  }, [layoutMode, viewMode, fgRef]);

  // Swap shared 3D materials when the search highlight or the theme changes.
  useEffect(() => {
    if (viewMode !== '3d') return;
    const nodes = useStore.getState().nodes;
    for (const [id, mesh] of meshIndex) {
      const n = nodes.get(id);
      if (n) paintMesh(mesh, n, paintedColor(n, colorMode, searchHighlightIds.has(id), theme));
    }
  }, [searchHighlightIds, viewMode, meshIndex, colorMode, theme]);

  // The 2D map stops drawing when it is at rest. It has no method to repaint,
  // but it does so when the zoom is set, also to the value that it has.
  useEffect(() => {
    if (viewMode !== '2d') return;
    const fg = fgRef.current as { zoom?: (k?: number) => unknown } | null;
    const zoom = fg?.zoom?.();
    if (typeof zoom === 'number') fg?.zoom?.(zoom);
  }, [searchHighlightIds, theme, text, viewMode, fgRef]);
}
