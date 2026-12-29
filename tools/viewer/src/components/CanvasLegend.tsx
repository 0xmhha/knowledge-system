'use client';

import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { GRAPH_GROUPS } from '@/lib/edges';
import { FALLBACK_KIND, NODE_KINDS } from '@/lib/nodeKinds';
import { usePersistedBool } from '@/lib/usePersistedState';
import ShapeIcon from './ShapeIcon';

interface EdgeStyleEntry {
  groupId: 'G1' | 'G2' | 'G3' | 'G4' | 'G5' | 'G6';
  label: string;
  dash: number[] | null;
  width: number;
}

const EDGE_STYLES: ReadonlyArray<EdgeStyleEntry> = [
  { groupId: 'G1', label: 'Structural',  dash: null,            width: 1.5 },
  { groupId: 'G2', label: 'Semantic',    dash: [6, 3],          width: 1.5 },
  { groupId: 'G3', label: 'Execution',   dash: null,            width: 1.5 },
  { groupId: 'G4', label: 'Concurrency', dash: [2, 2],          width: 1.5 },
  { groupId: 'G5', label: 'Distributed', dash: [6, 2, 2, 2],    width: 1.5 },
  { groupId: 'G6', label: 'Temporal',    dash: null,            width: 0.6 },
];

function EdgeIcon({ entry }: { entry: EdgeStyleEntry }) {
  const group = GRAPH_GROUPS.find(g => g.id === entry.groupId);
  const colorHex = group?.color ?? 0x888888;
  const color = `#${colorHex.toString(16).padStart(6, '0')}`;
  return (
    <svg width={18} height={14}>
      <line
        x1={1} y1={7} x2={17} y2={7}
        stroke={color}
        strokeWidth={entry.width}
        strokeDasharray={entry.dash ? entry.dash.join(',') : undefined}
      />
    </svg>
  );
}

// Persistence keys for legend state. Three pieces survive reloads: open
// flag, panel width, panel height. The default size fits every row without
// scrolling and stays clear of a graph framed in the middle of the canvas.
const LS_OPEN = 'ckg.canvasLegend.open';
const LS_W = 'ckg.canvasLegend.w';
const LS_H = 'ckg.canvasLegend.h2';
const DEFAULT_W = 180, DEFAULT_H = 350;
const MIN_W = 160, MAX_W = 480;
const MIN_H = 120, MAX_H = 680;
// Distance to the edges of the canvas, as in globals.css.
const MARGIN = 12;

// CanvasLegend renders in the bottom-right corner of the canvas-host as
// a tip overlay — small enough to leave the graph visible, draggable
// from its top-left corner to expand. Closed state collapses to a tiny
// "ℹ Legend" affordance pinned in the same corner.
//
// Bottom-right placement is intentional: top-right would compete with
// the (now-removed) ControlLayer slot some users still expect; bottom-
// right is empty real estate on most graph canvases. The top-left
// corner of the box hosts the resize grip — diagonally opposite the
// box's anchor (bottom-right) so dragging it grows toward the canvas
// centre, the natural expansion direction.
interface Props {
  // inFocusView is true while the focus view covers the map. The legend then
  // starts closed: open, it would take the room of the names on the right.
  inFocusView: boolean;
  // onFocusWidth reports the width an open legend takes from the focus view.
  onFocusWidth: (width: number) => void;
}

export default function CanvasLegend({ inFocusView, onFocusWidth }: Props) {
  // SSR-safe defaults so the build-time HTML matches the client's
  // first render. The hooks / effects below pull saved values after
  // mount so a returning user gets the previously-resized box on
  // their second render — one frame after the default size.
  const [openOnMap, setOpenOnMap] = usePersistedBool(LS_OPEN, true);
  const [openInFocus, setOpenInFocus] = useState(false);
  const open = inFocusView ? openInFocus : openOnMap;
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

  const toggle = () => (inFocusView ? setOpenInFocus(!open) : setOpenOnMap(!open));
  // Before the next paint, so the legend never shows over the names.
  useLayoutEffect(() => {
    onFocusWidth(open && inFocusView ? width + 2 * MARGIN : 0);
  }, [open, inFocusView, width, onFocusWidth]);

  // Resize handle drag — anchored at the bottom-right, the grip is at
  // the top-left of the box. Dragging the grip up/left grows the box
  // toward the canvas centre. dx/dy are inverted because the box's
  // origin is bottom-right.
  const onResizeStart = useCallback((e: React.MouseEvent) => {
    e.preventDefault();
    const startX = e.clientX, startY = e.clientY;
    const startW = wRef.current, startH = hRef.current;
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
      className="canvas-legend"
      style={{ width: `${width}px`, height: `${height}px` }}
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
        <div style={{ color: '#7d8188', fontSize: 10, margin: '0 0 4px 2px' }}>
          모양 = 2D 기준 (3D는 대응 입체) · 색 = TYPE 색 모드
        </div>
        {NODE_KINDS.map(k => (
          <div key={k.id} className="legend-row" data-node-kind={k.id}>
            <span className="legend-icon"><ShapeIcon kind={k.id} /></span>
            <span className="legend-label">{k.label}</span>
          </div>
        ))}
        <div className="legend-row" data-node-kind="other">
          <span className="legend-icon"><ShapeIcon kind={undefined} /></span>
          <span className="legend-label">{FALLBACK_KIND.label}</span>
        </div>
        <h5>Edge Styles</h5>
        {EDGE_STYLES.map(e => (
          <div key={e.groupId} className="legend-row">
            <span className="legend-icon"><EdgeIcon entry={e} /></span>
            <span className="legend-label">{e.label}</span>
            <span className="legend-tag">{e.groupId}</span>
          </div>
        ))}
      </div>
    </div>
  );
}
