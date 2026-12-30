import { memo, type FocusEvent, type KeyboardEvent, type RefObject } from 'react';
import { edgeColor, edgeDash, edgeWidth } from '@/lib/edges';
import { ORDER_RULES, SIDES, SIDE_OFF, SIDE_TITLES, type Side } from '@/lib/focusGraph';
import {
  ACTIVE_SIGN, type CenterCard, type PageButton as PlacedButton, type Picture, type PlacedEdge,
  type PlacedNode, type SideView, type TextSizes,
} from '@/lib/focusLayout';
import { nodeKindSpec, nodeKindText, SHAPE_PATHS } from '@/lib/nodeKinds';
import { domColor } from '@/lib/theme';
import type { GraphNode, NodeId } from '@/types';
import styles from './FocusView.module.css';

// Added to the width from the edge table. Lines here are few and long, so they
// can be heavier than on the map; those of the highlighted neighbor stand out.
const EDGE_EXTRA_WIDTH = 0.6;
const STRONG_EDGE_EXTRA_WIDTH = 1.8;
// Width of the invisible line that takes the pointer.
const EDGE_HIT_WIDTH = 12;

// Hover is what the pointer is over or the keyboard is on.
export type Hover = { node: NodeId } | { edge: string } | null;

interface Props {
  picture: Picture;
  // side is where the user is heading.
  side: Side;
  isLoading: boolean;
  hoveredNode: NodeId | null;
  centerRef: RefObject<SVGGElement>;
  onHover: (hover: Hover) => void;
  onHighlight: (side: Side, index: number) => void;
  onFocusNode: (side: Side, id: NodeId) => void;
  onPick: (side: Side, id: NodeId) => void;
}

// onActivate calls act for the keys that press a button.
const onActivate = (act: () => void) => (ev: KeyboardEvent) => {
  if (ev.key !== 'Enter' && ev.key !== ' ') return;
  ev.preventDefault();
  act();
};

// A click also moves the focus. Only a keyboard user needs the tooltip then.
const isKeyboardFocus = (ev: FocusEvent): boolean => ev.currentTarget.matches(':focus-visible');

const anchorOf = (side: Side): 'end' | 'start' => (side === 'in' ? 'end' : 'start');

function Glyph({ node, x, y, r }: { node: GraphNode; x: number; y: number; r: number }) {
  const { shape, color } = nodeKindSpec(node.type);
  return (
    <path
      d={SHAPE_PATHS[shape]} fill={domColor(color)} fillRule="evenodd"
      transform={`translate(${x} ${y}) scale(${r})`}
    />
  );
}

function Edge({ edge, isStrong, onHover }: {
  edge: PlacedEdge; isStrong: boolean; onHover: Props['onHover'];
}) {
  const color = domColor(edgeColor(edge.types[0]));
  const width = edgeWidth(edge.types[0]) + (isStrong ? STRONG_EDGE_EXTRA_WIDTH : EDGE_EXTRA_WIDTH);
  return (
    <g data-focus-edge={edge.types.join(' ')}>
      <path
        d={edge.path} fill="none" stroke={color} strokeWidth={width}
        strokeDasharray={edgeDash(edge.types[0])?.join(' ')}
      />
      <path d={edge.arrow} fill={color} />
      <path
        d={edge.path} fill="none" stroke="transparent" strokeWidth={EDGE_HIT_WIDTH}
        onMouseEnter={() => onHover({ edge: edge.key })} onMouseLeave={() => onHover(null)}
      />
    </g>
  );
}

function NeighborRow({ placed, isActive, picture, onHover, onFocusNode, onPick }: {
  placed: PlacedNode; isActive: boolean;
} & Pick<Props, 'picture' | 'onHover' | 'onFocusNode' | 'onPick'>) {
  const { node, side, label, box, isCandidate } = placed;
  const sizes = picture.textSizes;
  const highlight = isActive ? styles.candidate : styles.idleCandidate;
  return (
    <g
      className={styles.node} role="button" tabIndex={0}
      aria-label={`${SIDE_TITLES[side]}: ${label.name}, ${nodeKindText(node)}, ${label.mark}${label.detail}`}
      data-focus-node={node.id} data-side={side} data-candidate={isCandidate || undefined}
      onClick={() => onPick(side, node.id)} onKeyDown={onActivate(() => onPick(side, node.id))}
      onFocus={(ev) => {
        onFocusNode(side, node.id);
        if (isKeyboardFocus(ev)) onHover({ node: node.id });
      }}
      onBlur={() => onHover(null)}
      onMouseEnter={() => onHover({ node: node.id })} onMouseLeave={() => onHover(null)}
    >
      <rect
        x={box.x} y={box.y + 2} width={box.width} height={box.height - 4} rx={6}
        className={`${styles.row} ${isCandidate ? highlight : ''}`}
      />
      <Glyph node={node} x={placed.x} y={placed.y} r={picture.glyphRadius} />
      <text
        x={placed.labelX} y={placed.y - 2} fontSize={sizes.name}
        textAnchor={anchorOf(side)} className={styles.name} data-focus-name=""
      >
        {label.name}
      </text>
      <text
        x={placed.labelX} y={placed.y + sizes.detail + 1} fontSize={sizes.detail}
        textAnchor={anchorOf(side)} className={styles.detail}
      >
        {label.mark && <tspan className={styles.mark}>{label.mark}</tspan>}
        {label.detail}
      </text>
    </g>
  );
}

function PageButton({ button, symbol, label, onPress }: {
  button: PlacedButton; symbol: string; label: string; onPress: (index: number) => void;
}) {
  const { x, y, width, height, target } = button;
  const go = () => { if (target !== null) onPress(target); };
  return (
    <g
      role="button" tabIndex={0} aria-label={label} aria-disabled={target === null}
      className={styles.pageButton} onClick={go} onKeyDown={onActivate(go)}
    >
      <title>{label}</title>
      <rect x={x} y={y} width={width} height={height} rx={5} />
      <text x={x + width / 2} y={y + height / 2 + 4} fontSize={12} textAnchor="middle">{symbol}</text>
    </g>
  );
}

function SideFrame({ side, view, isActive, sizes, onHighlight }: {
  side: Side; view: SideView; isActive: boolean; sizes: TextSizes;
  onHighlight: Props['onHighlight'];
}) {
  const { box, isOff, total, title, pages } = view;
  const anchor = anchorOf(side);
  const goTo = (index: number) => onHighlight(side, index);
  return (
    <g data-focus-side={side} data-total={total} data-active={isActive || undefined}>
      <rect
        x={box.x} y={box.y - 4} width={box.width} height={box.height + 8} rx={8}
        className={isActive ? styles.activeSide : styles.side}
      />
      <text
        x={title.x} y={title.y} fontSize={sizes.title} textAnchor={anchor}
        className={isActive ? styles.activeTitle : styles.title} data-focus-heading=""
      >
        <title>{isOff ? SIDE_OFF : ORDER_RULES[side]}</title>
        {title.text + (isActive && total > 1 ? ACTIVE_SIGN : '')}
      </text>
      {pages && (
        <>
          <text
            x={pages.range.x} y={pages.range.y} fontSize={sizes.detail} textAnchor={anchor}
            className={styles.detail} data-focus-heading=""
          >
            {pages.range.text}
          </text>
          <PageButton
            button={pages.previous} symbol="▲" label={`${SIDE_TITLES[side]}: previous page`} onPress={goTo}
          />
          <PageButton
            button={pages.next} symbol="▼" label={`${SIDE_TITLES[side]}: next page`} onPress={goTo}
          />
        </>
      )}
    </g>
  );
}

function Center({ card, sizes, centerRef, onHover }: {
  card: CenterCard; sizes: TextSizes;
} & Pick<Props, 'centerRef' | 'onHover'>) {
  const { node, ring } = card;
  return (
    <g
      ref={centerRef} tabIndex={0} role="img" className={styles.center}
      aria-label={`Selected: ${card.lines.map(l => l.text).join('')}, ${nodeKindText(node)}`}
      data-focus-center={node.id}
      onFocus={(ev) => { if (isKeyboardFocus(ev)) onHover({ node: node.id }); }} onBlur={() => onHover(null)}
      onMouseEnter={() => onHover({ node: node.id })} onMouseLeave={() => onHover(null)}
    >
      <rect x={card.x} y={card.y} width={card.width} height={card.height} rx={10} className={styles.card} />
      <circle cx={ring.x} cy={ring.y} r={ring.r} className={styles.ring} />
      <Glyph node={node} x={ring.x} y={ring.y} r={card.glyphRadius} />
      {card.lines.map(line => (
        <text
          key={line.y} x={line.x} y={line.y} fontSize={sizes.title} textAnchor="middle"
          className={styles.centerName} data-focus-name=""
        >
          {line.text}
        </text>
      ))}
      <text
        x={card.place.x} y={card.place.y} fontSize={sizes.detail} textAnchor="middle"
        className={styles.detail} data-focus-place=""
      >
        {card.place.text}
      </text>
      {card.self && (
        <text
          x={card.self.x} y={card.self.y} fontSize={sizes.detail} textAnchor="middle"
          className={styles.detail} data-focus-self=""
        >
          {card.self.text}
        </text>
      )}
    </g>
  );
}

// FocusPicture draws the selected node and one page of its neighbors.
export default memo(function FocusPicture({
  picture, side, isLoading, hoveredNode, centerRef, onHover, onHighlight, onFocusNode, onPick,
}: Props) {
  const candidateId = picture.nodes.find(n => n.isCandidate && n.side === side)?.node.id;
  return (
    <>
      {picture.edges.map(edge => (
        <Edge
          key={edge.key} edge={edge} onHover={onHover}
          isStrong={edge.neighbor === candidateId || edge.neighbor === hoveredNode}
        />
      ))}
      {!isLoading && SIDES.map(s => (
        <SideFrame
          key={s} side={s} view={picture.sides[s]} isActive={s === side && picture.sides[s].total > 0}
          sizes={picture.textSizes} onHighlight={onHighlight}
        />
      ))}
      <Center card={picture.center} sizes={picture.textSizes} centerRef={centerRef} onHover={onHover} />
      {picture.nodes.map(placed => (
        <NeighborRow
          key={placed.node.id} placed={placed} isActive={placed.side === side} picture={picture}
          onHover={onHover} onFocusNode={onFocusNode} onPick={onPick}
        />
      ))}
    </>
  );
});
