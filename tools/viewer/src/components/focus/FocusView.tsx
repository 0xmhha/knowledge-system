'use client';

import {
  forwardRef, useCallback, useEffect, useImperativeHandle, useLayoutEffect, useMemo, useRef, useState,
  type CSSProperties,
} from 'react';
import type { IAPI } from '@/lib/api';
import { edgeLabel, edgeToGroup, resolveEdgeType } from '@/lib/edges';
import { SIDE_OFF, SIDE_TITLES, focusName, type Neighborhood, type Side } from '@/lib/focusGraph';
import { relationText } from '@/lib/focusLabels';
import { layoutFocus, type Area, type Picture, type Transform } from '@/lib/focusLayout';
import { nodeKindText } from '@/lib/nodeKinds';
import type { ShownKinds } from '@/lib/shownKinds';
import { fileReference } from '@/lib/symbolLabel';
import { usePersistedBool } from '@/lib/usePersistedState';
import { useCanvasText } from '@/lib/useTextSize';
import type { FocusState } from '@/lib/walk';
import { useStore } from '@/store/store';
import type { GraphNode, NodeId, TraceDirection } from '@/types';
import type { GraphCanvasHandle } from '../GraphCanvas';
import FocusPicture, { type Hover } from './FocusPicture';
import { measuresIn } from './measures';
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
  // coveredWidth is the width at the right end that an open legend covers.
  coveredWidth: number;
  // onKinds reports what the picture shows.
  onKinds: (kinds: ShownKinds) => void;
  onShowMap: () => void;
}

// The button of the closed legend stands in the corner.
const LEGEND_BUTTON_WIDTH = 110;

// The color and the dashes of a line come from its first edge type.
const kindsIn = (picture: Picture): ShownKinds => ({
  nodes: new Set([picture.center.node, ...picture.nodes.map(n => n.node)].map(n => n.type ?? '')),
  edges: new Set(picture.edges.map(e => edgeToGroup(e.types[0]))),
});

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

// hiddenText says how many neighbors the filters hide, and which filters. With
// two groups each says how many it is about; the one the button shows is last.
function hiddenText({ hidden, offKinds, hiddenBy }: Neighborhood, isAll: boolean): string {
  const count = sum(hidden);
  const all = count === 1 ? 'its only connection' : `all ${count} connections`;
  const lead = isAll ? `Filters hide ${all}` : `${count} more hidden by filters`;
  const groups = [
    { count: count - offKinds.count, names: hiddenBy },
    { count: offKinds.count, names: offKinds.types.map(edgeLabel) },
  ].filter(g => g.count > 0);
  const texts = groups.map(g => (groups.length > 1 ? `${g.count} by ` : '') + g.names.join(', '));
  return `${lead}: ${texts.join('; ')}`;
}

// HiddenNote names what the filters hide. Where the edge filter is the only
// reason, a button switches on the edge kinds in question.
function HiddenNote({ neighborhood, isAll, onShow }: {
  neighborhood: Neighborhood; isAll: boolean; onShow: (edgeTypes: string[]) => void;
}) {
  const { count, types } = neighborhood.offKinds;
  const text = hiddenText(neighborhood, isAll);
  return (
    <>
      <span data-focus-note="" title={text}>{text}</span>
      {count > 0 && (
        <button
          type="button" data-focus-note="" onClick={() => onShow(types)}
          title={`Switch on in the edge filter: ${types.map(edgeLabel).join(', ')}`}
        >
          {count === 1 ? 'Show it' : 'Show them'}
        </button>
      )}
    </>
  );
}

// emptyMessage explains a selected node without any neighbors.
function emptyMessage(
  neighborhood: Neighborhood | null, error: string | null, direction: TraceDirection,
): string {
  if (error) return `Could not load the connections (${error}).`;
  if (!neighborhood) return 'Loading connections…';
  return direction === 'both' ? 'No connections to other symbols' : 'No connections in this direction';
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
  { api, width, height, coveredWidth, onKinds, onShowMap }, ref,
) {
  const { focus, error, retry } = useFocusState(api);
  useWalkKeys(focus, error !== null);
  const direction = useStore(s => s.traceDirection);
  const text = useCanvasText();
  const walkTo = useStore(s => s.walkTo);
  const highlightNeighbor = useStore(s => s.highlightNeighbor);
  const setEdgeTypes = useStore(s => s.setEdgeTypeWhitelistBulk);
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
    area,
    textSizes: { name: text.name, detail: text.small, title: text.title },
    measures: measuresIn(text.ui),
  }), [focus, centerNode, direction, area, text]);

  useEffect(() => { if (picture) onKinds(kindsIn(picture)); }, [picture, onKinds]);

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

  const showEdgeTypes = (types: string[]) => {
    setEdgeTypes(types.map(resolveEdgeType), true);
    // The button that had the focus goes away.
    centerRef.current?.focus({ preventScroll: true });
  };

  if (!focus || !picture) return null;
  const { neighborhood, walk } = focus;
  const slide = walk.arrived === null ? '' : walk.arrived === 'out' ? styles.fromRight : styles.fromLeft;
  const tooltip = tooltipFor(hover, picture);
  const { center } = picture;
  const viewStyle = {
    width, '--legend-width': `${Math.max(coveredWidth, LEGEND_BUTTON_WIDTH)}px`,
  } as CSSProperties;
  const hiddenCount = neighborhood ? sum(neighborhood.hidden) : 0;
  const isEmpty = neighborhood?.sides.in.length === 0 && neighborhood.sides.out.length === 0;
  const hiddenNote = neighborhood && hiddenCount > 0 && (
    <HiddenNote neighborhood={neighborhood} isAll={isEmpty} onShow={showEdgeTypes} />
  );

  return (
    <section
      ref={viewRef} className={styles.view} style={viewStyle} aria-label="Selected node and its neighbors"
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

      {(isEmpty || !neighborhood) && (
        <div className={styles.message} style={{ top: center.y + center.height + 10 }} role="status">
          {hiddenNote || emptyMessage(neighborhood, error, direction)}
          {error && <button type="button" onClick={retry}>Try again</button>}
        </div>
      )}

      <div className={styles.bottomStrip}>
        <div className={styles.hiddenNote} data-focus-hidden={isEmpty ? 0 : hiddenCount}>
          {!isEmpty && hiddenNote}
        </div>
        {!isHintDone && <div>← → move along the graph · ↑ ↓ choose · Esc map</div>}
      </div>

      {tooltip && <Tooltip content={tooltip} transform={transform} width={width} height={height} />}
    </section>
  );
});
