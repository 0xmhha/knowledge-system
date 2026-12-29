'use client';

import {
  forwardRef, useCallback, useEffect, useImperativeHandle, useLayoutEffect, useMemo, useRef, useState,
} from 'react';
import type { IAPI } from '@/lib/api';
import { edgeLabel } from '@/lib/edges';
import { SIDE_OFF, SIDE_TITLES, focusName, type Neighborhood, type Side } from '@/lib/focusGraph';
import { relationText } from '@/lib/focusLabels';
import { layoutFocus, type Area, type Picture, type Transform } from '@/lib/focusLayout';
import { nodeKindText } from '@/lib/nodeKinds';
import { fileReference } from '@/lib/symbolLabel';
import { usePersistedBool } from '@/lib/usePersistedState';
import type { FocusState } from '@/lib/walk';
import { useStore } from '@/store/store';
import type { GraphNode, NodeId, TraceDirection } from '@/types';
import type { GraphCanvasHandle } from '../GraphCanvas';
import FocusPicture, { type Hover } from './FocusPicture';
import { measures } from './measures';
import { useFocusState } from './useFocusState';
import { usePanZoom } from './usePanZoom';
import { useWalkKeys } from './useWalkKeys';
import styles from './FocusView.module.css';

// Strips above and below the picture, for the buttons and the messages.
const TOP_STRIP = 62;
const BOTTOM_STRIP = 54;

const ZOOM_STEP = 1.4;
const TOOLTIP_WIDTH = 380;
const TOOLTIP_GAP = 6;

// The hint goes away once the user has walked this many steps.
const HINT_KEY = 'ckg.focusHintDone';
const HINT_STEPS = 3;

const ARROWS: Readonly<Record<Side, string>> = { in: '◀', out: '▶' };
const KEY_NAMES: Readonly<Record<Side, string>> = { in: 'Left arrow', out: 'Right arrow' };
const OFF_SIDE: Partial<Record<TraceDirection, Side>> = { callers: 'out', callees: 'in' };
const NO_NEIGHBORS = { in: [], out: [] };

interface Props {
  api: IAPI;
  width: number;
  height: number;
  onShowMap: () => void;
}

const sum = (n: Neighborhood['hidden']): number => n.in + n.out;

// emptyReason says why there is nothing to go to on a side.
function emptyReason(side: Side, neighborhood: Neighborhood | null, direction: TraceDirection): string {
  if (!neighborhood) return 'Loading…';
  if (OFF_SIDE[direction] === side) return SIDE_OFF;
  if (neighborhood.hidden[side] > 0) return 'Hidden by filters';
  return `Nothing ${SIDE_TITLES[side].toLowerCase()}`;
}

function WalkButton({ side, focus, direction, onWalk }: {
  side: Side; focus: FocusState; direction: TraceDirection; onWalk: (side: Side, id: NodeId) => void;
}) {
  const target = focus.neighborhood?.sides[side][focus.candidates[side]]?.node;
  const text = target ? focusName(target) : emptyReason(side, focus.neighborhood, direction);
  const isActive = target && focus.side === side;
  return (
    <button
      type="button" aria-disabled={!target} data-walk={side}
      className={`${styles.walk} ${side === 'in' ? styles.walkIn : styles.walkOut} ${isActive ? styles.walkActive : ''}`}
      title={target ? `Go to ${target.qualified_name ?? text} (${KEY_NAMES[side]})` : text}
      onClick={() => { if (target) onWalk(side, target.id); }}
    >
      <span className={styles.walkArrow} aria-hidden="true">{ARROWS[side]}</span>
      <span className={styles.walkName}>{text}</span>
    </button>
  );
}

// centerMessage explains a selected node without visible neighbors.
function centerMessage(
  { sides, hidden, hiddenBy }: Neighborhood, direction: TraceDirection,
): string {
  if (sides.in.length + sides.out.length > 0) return '';
  const count = sum(hidden);
  if (count === 0) {
    return direction === 'both' ? 'No connections to other symbols' : 'No connections in this direction';
  }
  return `Filters hide ${count === 1 ? 'its only connection' : `all ${count} connections`}: ${hiddenBy.join(', ')}`;
}

interface TooltipContent {
  title: string;
  lines: string[];
  // box is what the tooltip belongs to. It must not cover it.
  box: Area;
}

function describeNode(node: GraphNode, relation: string): Pick<TooltipContent, 'title' | 'lines'> {
  return {
    title: node.qualified_name || node.name || node.id,
    lines: [
      nodeKindText(node),
      ...(node.file_path ? [fileReference(node.file_path, node.start_line)] : []),
      ...(relation ? [relation] : []),
    ],
  };
}

function tooltipFor(hover: Hover, picture: Picture): TooltipContent | null {
  if (!hover) return null;
  if ('edge' in hover) {
    const edge = picture.edges.find(e => e.key === hover.edge);
    const row = picture.nodes.find(n => n.node.id === edge?.neighbor);
    if (!edge || !row) return null;
    return {
      title: `${focusName(edge.from)} → ${focusName(edge.to)}`,
      lines: [edge.types.map(edgeLabel).join(', ')],
      box: row.box,
    };
  }
  const { center } = picture;
  if (hover.node === center.node.id) return { ...describeNode(center.node, ''), box: center };
  const row = picture.nodes.find(n => n.node.id === hover.node);
  return row ? { ...describeNode(row.node, relationText(row.relation, row.side)), box: row.box } : null;
}

// Tooltip stands below its box, or above it in the lower half of the view.
function Tooltip({ content, transform, width, height }: {
  content: TooltipContent; transform: Transform; width: number; height: number;
}) {
  const { box } = content;
  const left = Math.max(TOOLTIP_GAP, Math.min(
    width - TOOLTIP_WIDTH - TOOLTIP_GAP, box.x * transform.k + transform.x));
  const top = box.y * transform.k + transform.y;
  const bottom = top + box.height * transform.k;
  const vertical = (top + bottom) / 2 > height / 2
    ? { bottom: height - top + TOOLTIP_GAP }
    : { top: bottom + TOOLTIP_GAP };
  return (
    <div className={styles.tooltip} style={{ left, maxWidth: TOOLTIP_WIDTH, ...vertical }} role="tooltip">
      <strong>{content.title}</strong>
      {content.lines.map(line => <div key={line}>{line}</div>)}
    </div>
  );
}

// useCenterFocus moves the keyboard focus to the node in the middle after a
// selection. A user who works in a list or on a button with the keyboard stays
// there.
function useCenterFocus(centerId: NodeId | null) {
  const centerRef = useRef<SVGGElement>(null);
  const viewRef = useRef<HTMLElement>(null);
  useLayoutEffect(() => {
    const active = document.activeElement;
    const isInUse = active && active !== document.body &&
      (viewRef.current?.contains(active) || active.matches(':focus-visible'));
    if (!isInUse) centerRef.current?.focus({ preventScroll: true });
  }, [centerId]);
  return { centerRef, viewRef };
}

// FocusView shows the selected node with one page of its neighbors, and lets
// the user walk from node to node. It covers the map.
export default forwardRef<GraphCanvasHandle, Props>(function FocusView(
  { api, width, height, onShowMap }, ref,
) {
  const { focus, error, retry } = useFocusState(api);
  useWalkKeys(focus, error !== null);
  const direction = useStore(s => s.traceDirection);
  const fontScale = useStore(s => s.fontSize);
  const walkTo = useStore(s => s.walkTo);
  const highlightNeighbor = useStore(s => s.highlightNeighbor);
  const centerId = focus?.centerId ?? null;
  const centerNode = useStore(s => (centerId ? s.nodes.get(centerId) : undefined));

  const area = useMemo<Area>(() => ({
    x: 0, y: TOP_STRIP, width, height: Math.max(0, height - TOP_STRIP - BOTTOM_STRIP),
  }), [width, height]);
  const picture = useMemo(() => focus && layoutFocus({
    center: centerNode ?? { id: focus.centerId },
    sides: focus.neighborhood?.sides ?? NO_NEIGHBORS,
    offSide: OFF_SIDE[direction] ?? null,
    self: focus.neighborhood?.self ?? [],
    candidates: focus.candidates,
    cameFrom: focus.cameFrom,
    area, fontScale, measures,
  }), [focus, centerNode, direction, area, fontScale]);

  const svgRef = useRef<SVGSVGElement>(null);
  const fit = picture?.fit ?? { x: 0, y: 0, k: 1 };
  const { transform, zoomBy, reset, handlers } = usePanZoom(
    svgRef, fit, `${centerId} ${width}x${height}`);
  useImperativeHandle(ref, () => ({
    zoomIn: () => zoomBy(ZOOM_STEP),
    zoomOut: () => zoomBy(1 / ZOOM_STEP),
    zoomReset: reset,
  }), [zoomBy, reset]);

  const { centerRef, viewRef } = useCenterFocus(centerId);
  const [hover, setHover] = useState<Hover>(null);
  useEffect(() => setHover(null), [centerId]);

  const [isHintDone, setHintDone] = usePersistedBool(HINT_KEY, false);
  const hasWalked = (focus?.walk.trail.length ?? 0) > HINT_STEPS;
  useEffect(() => { if (hasWalked) setHintDone(true); }, [hasWalked, setHintDone]);

  const sides = focus?.neighborhood?.sides;
  const onHighlight = useCallback((side: Side, index: number) => {
    const target = sides?.[side][index];
    if (target) highlightNeighbor(side, target.node.id);
  }, [sides, highlightNeighbor]);

  if (!focus || !picture) return null;
  const { neighborhood, walk } = focus;
  const slide = walk.arrived === null ? '' : walk.arrived === 'out' ? styles.fromRight : styles.fromLeft;
  const tooltip = tooltipFor(hover, picture);
  const { center } = picture;
  const message = neighborhood && centerMessage(neighborhood, direction);
  const hiddenCount = neighborhood && !message ? sum(neighborhood.hidden) : 0;

  return (
    <section
      ref={viewRef} className={styles.view} style={{ width }} aria-label="Selected node and its neighbors"
      data-focus-view={neighborhood ? 'ready' : 'loading'}
    >
      <svg ref={svgRef} className={styles.canvas} width={width} height={height} {...handlers}>
        <g transform={`translate(${transform.x} ${transform.y}) scale(${transform.k})`}>
          <g key={focus.centerId} className={slide}>
            <FocusPicture
              picture={picture} side={focus.side} isLoading={!neighborhood}
              hoveredNode={hover && 'node' in hover ? hover.node : null}
              centerRef={centerRef} onHover={setHover} onHighlight={onHighlight}
              onFocusNode={highlightNeighbor} onPick={walkTo}
            />
          </g>
        </g>
      </svg>

      <div className={styles.topStrip}>
        <WalkButton side="in" focus={focus} direction={direction} onWalk={walkTo} />
        <button type="button" className={styles.mapButton} onClick={onShowMap} title="Back to the map (Esc)">
          Map
        </button>
        <WalkButton side="out" focus={focus} direction={direction} onWalk={walkTo} />
      </div>

      {(message || !neighborhood) && (
        <div className={styles.message} style={{ top: center.y + center.height + 10 }} role="status">
          {message || (error ? `Could not load the connections (${error}).` : 'Loading connections…')}
          {error && <button type="button" onClick={retry}>Try again</button>}
        </div>
      )}

      <div className={styles.bottomStrip}>
        <div data-focus-hidden={hiddenCount}>
          {hiddenCount > 0 && `${hiddenCount} more hidden by filters: ${neighborhood?.hiddenBy.join(', ')}`}
        </div>
        {!isHintDone && <div>← → move along the graph · ↑ ↓ choose · Esc map</div>}
      </div>

      {tooltip && <Tooltip content={tooltip} transform={transform} width={width} height={height} />}
    </section>
  );
});
