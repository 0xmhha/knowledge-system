import { useEffect, useRef, type MutableRefObject } from 'react';
import { useStore } from '@/store/store';
import {
  ALPHA_BY_CONF, SEARCH_HIGHLIGHT_HEX,
  nodeColorHex, nodeMaterial,
} from '@/lib/encoding';
import type { ColorMode, NodeId, ViewMode } from '@/types';

interface UseGraphSimulationOptions {
  fgRef: MutableRefObject<unknown>;
  viewMode: ViewMode;
  colorMode: ColorMode;
  layoutMode: 'force' | 'dag';
  nodeCount: number;
  searchHighlightIds: Set<NodeId>;
  meshIndex: Map<NodeId, import('three').Mesh>;
}

export function useGraphSimulation({
  fgRef,
  viewMode,
  colorMode,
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

  // Swap shared 3D materials when the search highlight changes.
  useEffect(() => {
    if (viewMode !== '3d') return;
    const nodes = useStore.getState().nodes;
    for (const [id, mesh] of meshIndex) {
      const n = nodes.get(id);
      if (!n) continue;
      const hex = searchHighlightIds.has(id)
        ? SEARCH_HIGHLIGHT_HEX
        : nodeColorHex(n, colorMode);
      mesh.material = nodeMaterial(hex, ALPHA_BY_CONF[n.confidence ?? ''] ?? 1);
    }
  }, [searchHighlightIds, viewMode, meshIndex, colorMode]);

  // 2D repaint on highlight change (ForceGraph-2D idles after cooldown).
  useEffect(() => {
    if (viewMode !== '2d') return;
    (fgRef.current as { refresh?: () => void } | null)?.refresh?.();
  }, [searchHighlightIds, viewMode, fgRef]);
}
