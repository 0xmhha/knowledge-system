// Positions of everything in the focus view. A pure function: the same
// neighbors and size always give the same picture.
//
// The selected node is in the middle, the nodes with edges into it on the left,
// the nodes it has edges to on the right. Sizes are fixed: what does not fit
// the height goes to another page.

import type { GraphNode, NodeId } from '@/types';
import { edgeLabel } from '@/lib/edges';
import { SIDES, SIDE_TITLES, focusName, type BySide, type Neighbor, type Side } from '@/lib/focusGraph';
import { clipMiddle, describePlace, neighborLabels, wrapName, type Measure, type NodeLabel } from '@/lib/focusLabels';

const MAX_ROWS = 8;

// The empty space of a row, around its two lines of text.
const ROW_SPACE = 24;
const HEADER_SPACE = 20;
// A side with pages has a second line in its header, for the page buttons.
const PAGE_BUTTON_SIZE = 24;
const PAGE_BUTTON_GAP = 6;
const PAGED_HEADER_SPACE = 2 * PAGE_BUTTON_GAP + PAGE_BUTTON_SIZE;

const MARGIN = 8;
// In a narrow area the lines get short first, and then the names.
const MIN_LINE_WIDTH = 24;
const LINE_WIDTH = 50;
const MAX_LINE_WIDTH = 150;
const MIN_LABEL_WIDTH = 70;
const LABEL_WIDTH = 100;
const MAX_LABEL_WIDTH = 280;
const GLYPH_RADIUS = 7;
const LABEL_GAP = 9;
const ROW_PADDING = 8;
const ARROW_LENGTH = 8;
const ARROW_GAP = 4;
// Half the distance between the two lines to a neighbor with edges both ways.
const PAIR_OFFSET = 4;

const CARD_MIN_WIDTH = 110;
const CARD_MAX_WIDTH = 210;
const CARD_WIDTH_SHARE = 0.26;
const CARD_PADDING = 12;
const CARD_NAME_LINES = 3;
const RING_RADIUS = 25;
const CENTER_GLYPH_RADIUS = 14;
const CARD_LINE_SPREAD = 14;
const LINE_HEIGHT = 1.3;

export interface Area { x: number; y: number; width: number; height: number }
export interface Transform { x: number; y: number; k: number }
interface Point { x: number; y: number }

// Measures returns the width of a text at a font size.
export interface Measures {
  regular: (size: number) => Measure;
  bold: (size: number) => Measure;
}

// TextSizes holds the size in pixels of a neighbor's name, of the second line below
// it, and of the headings and the selected node.
export interface TextSizes { name: number; detail: number; title: number }

export interface FocusInput {
  center: GraphNode;
  sides: BySide<ReadonlyArray<Neighbor>>;
  // offSide is the side the user has turned off. It is empty, which says nothing
  // about the node.
  offSide: Side | null;
  self: ReadonlyArray<string>;
  // candidates holds the index of the highlighted neighbor per side. The page
  // it is on is the one in view.
  candidates: BySide<number>;
  cameFrom: NodeId | null;
  area: Area;
  textSizes: TextSizes;
  measures: Measures;
}

export interface PlacedText extends Point { text: string }

export interface CenterCard extends Area {
  node: GraphNode;
  ring: Point & { r: number };
  glyphRadius: number;
  lines: PlacedText[];
  // place tells symbols with the same name apart: "Callable · cks".
  place: PlacedText;
  self: PlacedText | null;
}

export interface PlacedNode extends Point {
  node: GraphNode;
  side: Side;
  relation: Neighbor;
  isCandidate: boolean;
  label: NodeLabel;
  labelX: number;
  // box is the clickable row, which also carries the highlight.
  box: Area;
}

export interface PlacedEdge {
  key: string;
  from: GraphNode;
  to: GraphNode;
  types: string[];
  neighbor: NodeId;
  path: string;
  arrow: string;
}

// PageButton leads to the neighbor at index target, or nowhere when it is null.
export interface PageButton extends Area { target: number | null }

// SideView is one side of the picture: its box, its heading, and the page that
// is in view.
export interface SideView {
  box: Area;
  isOff: boolean;
  total: number;
  title: PlacedText;
  // pages is null when everything fits one page.
  pages: { range: PlacedText; previous: PageButton; next: PageButton } | null;
}

// ACTIVE_SIGN follows the heading of the side that the up and down keys act on.
export const ACTIVE_SIGN = ' ↑↓';

export interface Picture {
  center: CenterCard;
  nodes: PlacedNode[];
  edges: PlacedEdge[];
  sides: BySide<SideView>;
  glyphRadius: number;
  textSizes: TextSizes;
  fit: Transform;
}

export function layoutFocus(input: FocusInput): Picture {
  const { area, textSizes, measures } = input;
  const center = placeCard(input);
  const inset = 2 * (GLYPH_RADIUS + ROW_PADDING) + LABEL_GAP;
  const room = (area.width - center.width) / 2 - MARGIN;
  const headerWidth = (hasTotal: boolean) =>
    Math.max(...SIDES.map(side => headerRoom(input, side, hasTotal)));
  // A narrow area leaves the total to the heading.
  const hasTotal = headerWidth(true) <= room - MIN_LINE_WIDTH;
  const labelWidth = Math.max(
    headerWidth(hasTotal) - inset,
    clamp(MIN_LABEL_WIDTH, room - MIN_LINE_WIDTH - inset, LABEL_WIDTH),
    Math.min(room - LINE_WIDTH - inset, MAX_LABEL_WIDTH));
  const lineWidth = clamp(MIN_LINE_WIDTH, room - labelWidth - inset, MAX_LINE_WIDTH);

  const rowHeight = textSizes.name + textSizes.detail + ROW_SPACE;
  const pageSize = clamp(1, Math.floor((area.height - headerHeight(input, true)) / rowHeight), MAX_ROWS);
  const columns = SIDES.map(side => placeColumn(input, side, {
    distance: center.width / 2 + lineWidth, width: labelWidth + inset, rowHeight, pageSize, hasTotal,
  }));
  const rows = columns.flatMap(c => c.rows);
  const labels = neighborLabels(
    rows, labelWidth, measures.regular(textSizes.name), measures.regular(textSizes.detail));

  const nodes = rows.map(({ neighbor, side, isCandidate, box }, i): PlacedNode => {
    const outward = outwardOf(side);
    const inner = innerEdge(box, side);
    const x = inner + outward * (ROW_PADDING + GLYPH_RADIUS);
    return {
      node: neighbor.node, side, relation: neighbor, isCandidate, box, label: labels[i],
      x, y: box.y + box.height / 2, labelX: x + outward * (GLYPH_RADIUS + LABEL_GAP),
    };
  });
  const needed = center.width + 2 * (lineWidth + labelWidth + inset + MARGIN);
  return {
    center, nodes, textSizes,
    edges: SIDES.flatMap(side => placeEdges(nodes.filter(n => n.side === side), center)),
    sides: { in: columns[0].view, out: columns[1].view },
    glyphRadius: GLYPH_RADIUS,
    fit: fitWidth(area, needed),
  };
}

const clamp = (min: number, value: number, max: number): number =>
  Math.max(min, Math.min(max, value));

const outwardOf = (side: Side): 1 | -1 => (side === 'in' ? -1 : 1);
const innerEdge = (box: Area, side: Side): number => (side === 'in' ? box.x + box.width : box.x);

// fitWidth shrinks the picture around its middle when the area is narrower than
// the smallest layout.
function fitWidth(area: Area, needed: number): Transform {
  const k = Math.min(1, area.width / needed);
  const cx = area.x + area.width / 2;
  const cy = area.y + area.height / 2;
  return { x: cx * (1 - k), y: cy * (1 - k), k };
}

function placeCard(input: FocusInput): CenterCard {
  const { center: node, area, self, textSizes: sizes } = input;
  const bold = input.measures.bold(sizes.title);
  const detail = input.measures.regular(sizes.detail);
  const maxWidth = clamp(CARD_MIN_WIDTH, area.width * CARD_WIDTH_SHARE, CARD_MAX_WIDTH);
  const names = wrapName(focusName(node), maxWidth - 2 * CARD_PADDING, CARD_NAME_LINES, bold);
  const place = clipMiddle(describePlace(node), maxWidth - 2 * CARD_PADDING, detail);
  const selfText = self.length > 0 ? `↻ ${edgeLabel(self[0])} itself` : '';
  const width = Math.max(
    CARD_MIN_WIDTH, 2 * CARD_PADDING + Math.max(detail(place), detail(selfText), ...names.map(bold)));
  const line = sizes.title * LINE_HEIGHT;
  const height = 3 * CARD_PADDING + 2 * RING_RADIUS + line * (names.length + (selfText ? 2 : 1));
  const x = area.x + (area.width - width) / 2;
  const y = area.y + (area.height - height) / 2;
  const cx = x + width / 2;
  const lineY = (i: number) => y + 2 * CARD_PADDING + 2 * RING_RADIUS + sizes.title + i * line;
  return {
    node, x, y, width, height,
    ring: { x: cx, y: y + CARD_PADDING + RING_RADIUS, r: RING_RADIUS },
    glyphRadius: CENTER_GLYPH_RADIUS,
    lines: names.map((text, i) => ({ text, x: cx, y: lineY(i) })),
    place: { text: place, x: cx, y: lineY(names.length) },
    self: selfText ? { text: selfText, x: cx, y: lineY(names.length + 1) } : null,
  };
}

const titleOf = ({ sides, offSide }: FocusInput, side: Side): string =>
  `${SIDE_TITLES[side]} ${side === offSide ? 'off' : sides[side].length}`;

const headerHeight = ({ textSizes }: FocusInput, hasPages: boolean): number =>
  textSizes.title * LINE_HEIGHT + (hasPages ? PAGED_HEADER_SPACE : HEADER_SPACE);

// headerRoom is the width a heading and the page buttons need.
function headerRoom(input: FocusInput, side: Side, hasTotal: boolean): number {
  const { sides, measures, textSizes: sizes } = input;
  const total = sides[side].length;
  const title = measures.bold(sizes.title)(titleOf(input, side) + ACTIVE_SIGN);
  const range = measures.regular(sizes.detail)(rangeText(total, total, hasTotal ? total : null));
  const buttons = 2 * PAGE_BUTTON_SIZE + 2 * PAGE_BUTTON_GAP;
  return 2 * ROW_PADDING + Math.max(title, total > 1 ? range + buttons : 0);
}

const rangeText = (first: number, last: number, total: number | null): string =>
  `${first}–${last}${total === null ? '' : ` of ${total}`}`;

interface ColumnSize {
  distance: number;
  width: number;
  rowHeight: number;
  pageSize: number;
  hasTotal: boolean;
}

function placeColumn(input: FocusInput, side: Side, size: ColumnSize) {
  const { area } = input;
  const { distance, width, rowHeight, pageSize, hasTotal } = size;
  const all = input.sides[side];
  const candidate = input.candidates[side];
  const first = Math.floor(Math.max(0, candidate) / pageSize) * pageSize;
  const shown = all.slice(first, first + pageSize);

  const cx = area.x + area.width / 2;
  const x = side === 'in' ? cx - distance - width : cx + distance;
  // A side with pages keeps its height on the last one, so that the page
  // buttons stay under the pointer.
  const hasPages = all.length > pageSize;
  const header = headerHeight(input, hasPages);
  const height = header + (hasPages ? pageSize : shown.length) * rowHeight;
  const y = area.y + (area.height - height) / 2;
  const box = { x, y, width, height };
  const rows = shown.map((neighbor, i) => ({
    neighbor, side, isCandidate: first + i === candidate,
    isCameFrom: neighbor.node.id === input.cameFrom,
    box: { x, y: y + header + i * rowHeight, width, height: rowHeight },
  }));
  return { view: placeHeader(input, side, box, { first, pageSize, hasTotal }), rows };
}

// placeHeader puts the heading next to the card, and below it the page in view
// with the buttons at the other end of the line.
function placeHeader(
  input: FocusInput, side: Side, box: Area,
  { first, pageSize, hasTotal }: { first: number; pageSize: number; hasTotal: boolean },
): SideView {
  const { textSizes } = input;
  const total = input.sides[side].length;
  const x = innerEdge(box, side) + outwardOf(side) * ROW_PADDING;
  const title = { text: titleOf(input, side), x, y: box.y + textSizes.title };
  const heading = { box, isOff: side === input.offSide, total, title };
  if (total <= pageSize) return { ...heading, pages: null };

  const last = Math.min(total, first + pageSize);
  const top = box.y + textSizes.title * LINE_HEIGHT + PAGE_BUTTON_GAP;
  const buttonsWidth = 2 * PAGE_BUTTON_SIZE + PAGE_BUTTON_GAP;
  const left = side === 'in' ? box.x + ROW_PADDING : box.x + box.width - ROW_PADDING - buttonsWidth;
  const button = (offset: number, target: number | null): PageButton => ({
    x: left + offset, y: top, width: PAGE_BUTTON_SIZE, height: PAGE_BUTTON_SIZE, target,
  });
  return {
    ...heading,
    pages: {
      range: {
        text: rangeText(first + 1, last, hasTotal ? total : null), x,
        y: top + PAGE_BUTTON_SIZE / 2 + textSizes.detail / 3,
      },
      previous: button(0, first > 0 ? first - pageSize : null),
      next: button(PAGE_BUTTON_SIZE + PAGE_BUTTON_GAP, last < total ? last : null),
    },
  };
}

// placeEdges draws one line per neighbor and direction. The lines of a side
// leave the card a little apart, in the order of their neighbors.
function placeEdges(nodes: PlacedNode[], card: CenterCard): PlacedEdge[] {
  const lines = nodes.flatMap(n =>
    (['out', 'in'] as const).filter(d => n.relation[d].length > 0).map(d => ({ n, d })));
  const spread = Math.min(
    CARD_LINE_SPREAD, (card.height - 2 * CARD_PADDING) / Math.max(1, lines.length - 1));

  return lines.map(({ n, d }, i): PlacedEdge => {
    const outward = outwardOf(n.side);
    const isPair = n.relation.in.length > 0 && n.relation.out.length > 0;
    const offset = isPair ? (d === 'in' ? PAIR_OFFSET : -PAIR_OFFSET) : 0;
    const atCard: Point = {
      x: card.x + (outward > 0 ? card.width : 0),
      y: card.y + card.height / 2 + (i - (lines.length - 1) / 2) * spread,
    };
    const atNode: Point = { x: n.x - outward * (GLYPH_RADIUS + ARROW_GAP), y: n.y + offset };
    const [from, to] = d === 'out' ? [card.node, n.node] : [n.node, card.node];
    return {
      key: `${from.id}\n${to.id}`, from, to, types: n.relation[d], neighbor: n.node.id,
      ...(d === 'out' ? drawLine(atCard, atNode) : drawLine(atNode, atCard)),
    };
  });
}

// drawLine leaves and arrives horizontally, so that the lines of neighboring
// rows stay apart and the arrowheads point at the names.
function drawLine(start: Point, end: Point): { path: string; arrow: string } {
  const dir = Math.sign(end.x - start.x) || 1;
  const tipX = end.x - dir * ARROW_LENGTH;
  const bend = (tipX - start.x) / 2;
  const at = (x: number, y: number) => `${x.toFixed(1)} ${y.toFixed(1)}`;
  return {
    path: `M${at(start.x, start.y)}C${at(start.x + bend, start.y)} ${at(tipX - bend, end.y)} ${at(tipX, end.y)}`,
    arrow: `M${at(end.x, end.y)}l${-dir * ARROW_LENGTH} -4v8Z`,
  };
}
