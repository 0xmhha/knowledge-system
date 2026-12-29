'use client';

import { useStore } from '@/store/store';
import type { RenderedCounts } from './GraphCanvas';

interface Props {
  drawn: RenderedCounts;
  onHome: () => void;
}

export default function BottomBar({ drawn, onHome }: Props) {
  const loadedNodes = useStore(s => s.visibleIds.size);
  const lastRenderMs = useStore(s => s.lastRenderMs);

  const loadedEdges = useStore(s => {
    let n = 0;
    for (const id of s.visibleIds) {
      const outs = s.edgesBySrc.get(id);
      if (!outs) continue;
      for (const e of outs) if (s.visibleIds.has(e.dst)) n++;
    }
    return n;
  });

  const allDrawn = drawn.nodes === loadedNodes && drawn.edges === loadedEdges;

  return (
    <div className="bottombar">
      <span style={{ display: 'inline-flex', gap: 4 }}>
        <button title="Home" onClick={onHome}>🏠</button>
      </span>
      <span
        style={{ color: 'var(--accent)' }}
        title="Nodes and edges drawn on the map. Filters can hide loaded ones."
      >
        {lastRenderMs.toFixed(0)} ms · map: {drawn.nodes} nodes / {drawn.edges} edges
        {!allDrawn && ` (${loadedNodes} / ${loadedEdges} loaded)`}
      </span>
    </div>
  );
}
