'use client';

import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { GRAPH_GROUPS, groupDash, OTHER_GROUP, type GraphGroupSpec } from '@/lib/edges';
import { FALLBACK_KIND, NODE_KINDS } from '@/lib/nodeKinds';
import type { ShownKinds } from '@/lib/shownKinds';
import { domColor } from '@/lib/theme';
import { usePersistedBool } from '@/lib/usePersistedState';
import ShapeIcon from './ShapeIcon';

const EDGE_GROUPS: ReadonlyArray<GraphGroupSpec> = [...GRAPH_GROUPS, OTHER_GROUP];
const KNOWN_KINDS: ReadonlySet<string> = new Set(NODE_KINDS.map(k => k.id));

function EdgeIcon({ group }: { group: GraphGroupSpec }) {
  return (
    <svg width={18} height={14}>
      <line
        x1={1} y1={7} x2={17} y2={7} stroke={domColor(group.color)} strokeWidth={1.5}
        strokeDasharray={groupDash(group.id)?.join(',')}
      />
    </svg>
  );
}

// Persistence keys for legend state. Three pieces survive reloads: open flag,
// panel width, panel height. The height is a maximum: a short legend stays short.
const LS_OPEN = 'ckg.canvasLegend.open';
const LS_W = 'ckg.canvasLegend.w';
const LS_H = 'ckg.canvasLegend.h2';
const DEFAULT_W = 180, DEFAULT_H = 480;
const MIN_W = 160, MAX_W = 480;
const MIN_H = 120, MAX_H = 680;
// Distance to the edges of the canvas, as in globals.css.
const MARGIN = 12;

interface Props {
  // kinds are those on the screen. The legend explains no others.
  kinds: ShownKinds;
  // onWidth reports the width that an open legend takes, 0 when it is closed.
  onWidth: (width: number) => void;
}

// CanvasLegend stands in the bottom-right corner of the canvas. It starts as a
// small button, because it covers nodes or takes room from their names. The grip
// to resize it is at the opposite corner, where it can grow.
export default function CanvasLegend({ kinds, onWidth }: Props) {
  // SSR-safe defaults so the build-time HTML matches the client's
  // first render. The hooks / effects below pull saved values after
  // mount so a returning user gets the previously-resized box on
  // their second render — one frame after the default size.
  const [open, setOpen] = usePersistedBool(LS_OPEN, false);
  const [width, setWidth] = useState<number>(DEFAULT_W);
  const [height, setHeight] = useState<number>(DEFAULT_H);
  useEffect(() => {
    if (typeof localStorage === 'undefined') return;
    try {
      const wv = parseInt(localStorage.getItem(LS_W) ?? '', 10);
      if (Number.isFinite(wv)) setWidth(Math.min(MAX_W, Math.max(MIN_W, wv)));
      const hv = parseInt(localStorage.getItem(LS_H) ?? '', 10);
      if (Number.isFinite(hv)) setHeight(Math.min(MAX_H, Math.max(MIN_H, hv)));
    } catch { /* ignore */ }
  }, []);
  const wRef = useRef(width); wRef.current = width;
  const hRef = useRef(height); hRef.current = height;
  const boxRef = useRef<HTMLDivElement>(null);

  const toggle = () => setOpen(!open);
  // Before the next paint, so the picture never shows in the wrong place.
  useLayoutEffect(() => onWidth(open ? width + 2 * MARGIN : 0), [open, width, onWidth]);

  // Resize handle drag — anchored at the bottom-right, the grip is at
  // the top-left of the box. Dragging the grip up/left grows the box
  // toward the canvas centre. dx/dy are inverted because the box's
  // origin is bottom-right.
  const onResizeStart = useCallback((e: React.MouseEvent) => {
    e.preventDefault();
    const startX = e.clientX, startY = e.clientY;
    const startW = wRef.current, startH = boxRef.current?.offsetHeight ?? hRef.current;
    const onMove = (ev: MouseEvent) => {
      const dx = startX - ev.clientX;
      const dy = startY - ev.clientY;
      const nextW = Math.min(MAX_W, Math.max(MIN_W, startW + dx));
      const nextH = Math.min(MAX_H, Math.max(MIN_H, startH + dy));
      setWidth(nextW);
      setHeight(nextH);
    };
    const onUp = () => {
      window.removeEventListener('mousemove', onMove);
      window.removeEventListener('mouseup', onUp);
      try {
        localStorage.setItem(LS_W, String(wRef.current));
        localStorage.setItem(LS_H, String(hRef.current));
      } catch { /* ignore */ }
    };
    window.addEventListener('mousemove', onMove);
    window.addEventListener('mouseup', onUp);
  }, []);

  if (!open) {
    return (
      <button
        type="button"
        className="canvas-legend-trigger"
        onClick={toggle}
        title="Show node/edge legend"
        aria-label="Show legend"
      >
        ℹ Legend
      </button>
    );
  }

  return (
    <div
      ref={boxRef}
      className="canvas-legend"
      style={{ width, maxHeight: `min(${height}px, 100% - ${2 * MARGIN}px)` }}
    >
      <div
        className="canvas-legend-resizer"
        onMouseDown={onResizeStart}
        role="separator"
        aria-orientation="horizontal"
        aria-label="Resize legend"
        title="Drag to resize"
      />
      <div className="canvas-legend-header">
        <span className="canvas-legend-title">Legend</span>
        <button
          type="button"
          className="canvas-legend-close"
          onClick={toggle}
          title="Close legend"
          aria-label="Close legend"
        >
          ✕
        </button>
      </div>
      <div className="canvas-legend-body">
        <h5>Node Shapes</h5>
        <div style={{ color: 'var(--sub)', margin: '0 0 4px 2px' }}>
          모양 = 2D 기준 (3D는 대응 입체) · 색 = TYPE 색 모드
        </div>
        {NODE_KINDS.filter(k => kinds.nodes.has(k.id)).map(k => (
          <div key={k.id} className="legend-row" data-node-kind={k.id}>
            <span className="legend-icon"><ShapeIcon kind={k.id} /></span>
            <span className="legend-label">{k.label}</span>
          </div>
        ))}
        {[...kinds.nodes].some(kind => !KNOWN_KINDS.has(kind)) && (
          <div className="legend-row" data-node-kind="other">
            <span className="legend-icon"><ShapeIcon kind={undefined} /></span>
            <span className="legend-label">{FALLBACK_KIND.label}</span>
          </div>
        )}
        {kinds.edges.size > 0 && <h5>Edge Styles</h5>}
        {EDGE_GROUPS.filter(g => kinds.edges.has(g.id)).map(g => (
          <div key={g.id} className="legend-row" data-edge-group={g.id}>
            <span className="legend-icon"><EdgeIcon group={g} /></span>
            <span className="legend-label">{g.label}</span>
            <span className="legend-tag">{g.id}</span>
          </div>
        ))}
      </div>
    </div>
  );
}
