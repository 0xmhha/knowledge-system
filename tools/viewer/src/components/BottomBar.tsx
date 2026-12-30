'use client';

import { useStore } from '@/store/store';
import type { RenderedCounts } from './GraphCanvas';

interface Props {
  drawn: RenderedCounts;
  onHome: () => void;
}

const FONT_SIZES: Record<string, number> = { S: 0.85, M: 1.0, L: 1.2 };

export default function BottomBar({ drawn, onHome }: Props) {
  const loadedNodes = useStore(s => s.visibleIds.size);
  const lastRenderMs = useStore(s => s.lastRenderMs);
  const setFontSize = useStore(s => s.setFontSize);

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
      <span style={{ marginLeft: 'auto', display: 'inline-flex', gap: 4 }}>
        <span style={{ color: 'var(--sub)', marginRight: 4 }}>font</span>
        {(['S', 'M', 'L'] as const).map(label => (
          <button
            key={label}
            onClick={() => {
              setFontSize(FONT_SIZES[label]);
              try { localStorage.setItem('ckg.fontSize', label); } catch { /* ignore */ }
            }}
          >
            {label}
          </button>
        ))}
      </span>
    </div>
  );
}
