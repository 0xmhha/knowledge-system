'use client';

import { useStore } from '@/store/store';
import { SIDE_TITLES } from '@/lib/focusGraph';
import type { TraceDirection } from '@/types';

const DIRS: Array<{ id: TraceDirection; label: string; title: string }> = [
  { id: 'callers', label: `◀ ${SIDE_TITLES.in}`,
    title: 'Show only the incoming connections: what calls, uses, or contains the selected node' },
  { id: 'both',    label: '◆ Both', title: 'Show the connections in both directions' },
  { id: 'callees', label: `${SIDE_TITLES.out} ▶`,
    title: 'Show only the outgoing connections: what the selected node calls, uses, or contains' },
];

// TraceControls chooses which side of the selected node the focus view shows.
// Without a selected node the buttons are disabled.
export default function TraceControls() {
  const dir = useStore(s => s.traceDirection);
  const setDir = useStore(s => s.setTraceDirection);
  const anchorId = useStore(s => s.anchorId);
  const anchorName = useStore(s => {
    if (!s.anchorId) return null;
    return s.nodes.get(s.anchorId)?.name ?? null;
  });
  const disabled = anchorId === null;

  const heading = anchorName
    ? `Trace from ${anchorName}`
    : 'Trace (click a node first)';
  const dirHint = disabled
    ? 'Select a node to use these buttons.'
    : '';

  return (
    <div className={`trace-controls${disabled ? ' is-disabled' : ''}`}>
      <h4 title={dirHint}>{heading}</h4>
      {DIRS.map(d => (
        <button
          key={d.id}
          className={dir === d.id ? 'active' : ''}
          onClick={() => setDir(d.id)}
          title={disabled ? dirHint : d.title}
          disabled={disabled}
        >
          {d.label}
        </button>
      ))}
    </div>
  );
}
