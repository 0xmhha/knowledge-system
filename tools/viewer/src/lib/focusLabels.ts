// Names for the focus view: shortened to a width, and never the same twice.

import type { GraphNode } from '@/types';
import { fileReference, symbolScope } from '@/lib/symbolLabel';
import { focusName, type Neighbor, type Side } from '@/lib/focusGraph';
import { compareEdgeTypes, edgeLabel } from '@/lib/edges';
import { nodeKindLabel } from '@/lib/nodeKinds';

const ELLIPSIS = '…';
// Share of the kept characters that come from the start of a shortened name.
const HEAD_SHARE = 0.6;
const SEPARATOR = ' · ';

export type Measure = (text: string) => number;

// NodeLabel is what stands next to a node: its name, and below it an optional
// mark, the relation, and the place where the symbol lives.
export interface NodeLabel {
  name: string;
  mark: string;
  detail: string;
}

export interface Labelled {
  neighbor: Neighbor;
  side: Side;
  isCameFrom: boolean;
}

const CAME_FROM = '↩ came from';

// clipMiddle keeps both ends of a name: long names of related symbols often
// differ only at the end.
export function clipMiddle(text: string, width: number, measure: Measure): string {
  if (measure(text) <= width) return text;
  const clip = (kept: number): string => {
    const head = Math.ceil(kept * HEAD_SHARE);
    return text.slice(0, head) + ELLIPSIS + text.slice(text.length - (kept - head));
  };
  let low = 1;
  let high = text.length - 1;
  while (low < high) {
    const mid = Math.ceil((low + high) / 2);
    if (measure(clip(mid)) <= width) low = mid;
    else high = mid - 1;
  }
  return clip(low);
}

// relationText lists the edge kinds. Arrows point the way they do on screen;
// they are needed only for a neighbor with edges both ways.
export function relationText(neighbor: Neighbor, side: Side): string {
  const kinds = (types: string[]) => types.map(edgeLabel).join(', ');
  if (neighbor.in.length === 0) return kinds(neighbor.out);
  if (neighbor.out.length === 0) return kinds(neighbor.in);
  const [away, back] = side === 'out' ? ['→', '←'] : ['←', '→'];
  return `${away} ${kinds(neighbor.out)} ${back} ${kinds(neighbor.in)}`;
}

// shortRelation is the first edge kind and the number of the others.
function shortRelation(neighbor: Neighbor): string {
  const kinds = [...new Set([...neighbor.out, ...neighbor.in])].sort(compareEdgeTypes);
  return edgeLabel(kinds[0]) + (kinds.length > 1 ? ` +${kinds.length - 1}` : '');
}

function fitRelation(neighbor: Neighbor, side: Side, width: number, measure: Measure): string {
  const text = relationText(neighbor, side);
  return measure(text) <= width ? text : clipMiddle(shortRelation(neighbor), width, measure);
}

// afterMark returns the most that fits behind the mark in whole words. The mark
// leaves so little room that a shortened text would be a letter or two.
function afterMark(neighbor: Neighbor, side: Side, place: string, room: number, measure: Measure): string {
  const relations = [relationText(neighbor, side), shortRelation(neighbor)];
  const tail = place && SEPARATOR + place;
  return [...relations.map(r => r + tail), ...relations]
    .map(text => SEPARATOR + text)
    .find(text => measure(text) <= room) ?? '';
}

// A relative import such as "./style.css" has "." as its folder, which says
// nothing.
const lastSegments = (path: string, n: number): string =>
  path.split('/').filter(part => !/^\.*$/.test(part)).slice(-n).join('/');
const scopeOf = (n: GraphNode): string => symbolScope(n.qualified_name ?? '');

// Each step says more about where a symbol lives than the one before.
const PLACES: ReadonlyArray<(n: GraphNode) => string> = [
  n => lastSegments(scopeOf(n), 1),
  n => lastSegments(scopeOf(n), 2),
  n => (n.file_path ? fileReference(lastSegments(n.file_path, 1), n.start_line) : scopeOf(n)),
];

// describePlace says what a node is and where it lives: "Type · sqlite".
export function describePlace(node: GraphNode): string {
  return [node.type && nodeKindLabel(node.type), PLACES[0](node)].filter(Boolean).join(SEPARATOR);
}

// neighborLabels names the neighbors in view so that no two of them read the
// same. Only the names that clash get a longer place.
export function neighborLabels(
  neighbors: ReadonlyArray<Labelled>, width: number,
  measureName: Measure, measureDetail: Measure,
): NodeLabel[] {
  const steps = neighbors.map(() => 0);
  const labelAt = ({ neighbor: n, side, isCameFrom }: Labelled, step: number): NodeLabel => {
    const name = clipMiddle(focusName(n.node), width, measureName);
    const place = PLACES[step](n.node);
    if (isCameFrom) {
      const room = width - measureDetail(CAME_FROM);
      return { name, mark: CAME_FROM, detail: afterMark(n, side, place, room, measureDetail) };
    }
    const tail = place && SEPARATOR + clipMiddle(place, width / 2, measureDetail);
    const relation = fitRelation(n, side, width - measureDetail(tail), measureDetail);
    return { name, mark: '', detail: relation + tail };
  };
  for (;;) {
    const labels = neighbors.map((n, i) => labelAt(n, steps[i]));
    const texts = labels.map(l => l.name + SEPARATOR + l.mark + l.detail);
    const longer = texts.flatMap((t, i) =>
      (texts.indexOf(t) !== texts.lastIndexOf(t) && steps[i] < PLACES.length - 1 ? [i] : []));
    if (longer.length === 0) return labels;
    for (const i of longer) steps[i]++;
  }
}

// Shares of the room in all lines that wrapName tries to fill. Two lines in a
// row always hold more than one line's width, so half of the room always fits.
const FILL_SHARES = [1, 0.9, 0.8, 0.7, 0.6, 0.5];

// wrapName breaks a name into lines at word boundaries, and shortens it when it
// needs more lines than there are.
export function wrapName(
  name: string, width: number, maxLines: number, measure: Measure,
): string[] {
  const whole = breakLines(name, width, measure);
  if (whole.length <= maxLines) return whole;
  const tries = FILL_SHARES.map(share =>
    breakLines(clipMiddle(name, share * width * maxLines, measure), width, measure));
  return tries.find(lines => lines.length <= maxLines) ?? tries[tries.length - 1];
}

function breakLines(text: string, width: number, measure: Measure): string[] {
  const words = text.match(/[A-Z]+(?![a-z])|[A-Z]?[a-z0-9]+|./gsu) ?? [text];
  const lines = [''];
  for (const word of words) {
    const parts = measure(word) > width ? [...word] : [word];
    for (const part of parts) {
      const line = lines[lines.length - 1];
      if (line && measure(line + part) > width) lines.push(part);
      else lines[lines.length - 1] = line + part;
    }
  }
  return lines;
}
