// Which nodes and relations surround the selected node, after the user's
// filters. Pure functions over what the store has loaded.

import type { GraphEdge, GraphNode, NodeId, TraceDirection } from '@/types';
import { compareEdgeTypes, edgeLabel, isRuntimeEdge, resolveEdgeType } from '@/lib/edges';
import { EXTERNAL_KIND, nodeKindLabel } from '@/lib/nodeKinds';
import { shortSymbolName } from '@/lib/symbolLabel';
import { isTestPath } from '@/lib/testFilter';

// Side is where a neighbor stands: 'in' is left, for nodes with edges into the
// selected one, 'out' is right, for nodes it has edges to.
export type Side = 'in' | 'out';
export const SIDES: ReadonlyArray<Side> = ['in', 'out'];
export const oppositeOf = (side: Side): Side => (side === 'in' ? 'out' : 'in');

export type BySide<T> = Readonly<Record<Side, T>>;

export interface Neighbor {
  node: GraphNode;
  // Edge kinds from the neighbor and to it, in reading order.
  in: string[];
  out: string[];
}

export interface Neighborhood {
  sides: BySide<Neighbor[]>;
  // Edge kinds from the node to itself.
  self: string[];
  // hidden counts the neighbors the filters take away.
  hidden: BySide<number>;
  // offKinds are those of them that only the edge filter hides: they appear once
  // the edge kinds in types are switched on.
  offKinds: { count: number; types: string[] };
  // hiddenBy names the filters that hide the others.
  hiddenBy: string[];
}

export interface FocusFilters {
  edgeTypeWhitelist: ReadonlySet<string>;
  hiddenNodeKinds: ReadonlySet<string>;
  excludeTests: boolean;
  traceDirection: TraceDirection;
}

// GraphIndex is the part of the store the focus view reads.
export interface GraphIndex {
  nodes: ReadonlyMap<NodeId, GraphNode>;
  edgesBySrc: ReadonlyMap<NodeId, GraphEdge[]>;
  edgesByDst: ReadonlyMap<NodeId, GraphEdge[]>;
  // edgesLoaded names the nodes whose edges are all in the two maps. For any
  // other node the maps may hold only the edges shared with a loaded one.
  edgesLoaded: ReadonlySet<NodeId>;
}

interface Relations { in: string[]; out: string[] }

function relationsOf(id: NodeId, index: GraphIndex): Map<NodeId, Relations> {
  const relations = new Map<NodeId, Relations>();
  const add = (other: NodeId, side: Side, type: string) => {
    const entry = relations.get(other) ?? { in: [], out: [] };
    if (!entry[side].includes(type)) entry[side].push(type);
    relations.set(other, entry);
  };
  for (const e of index.edgesByDst.get(id) ?? []) add(e.src, 'in', e.type);
  for (const e of index.edgesBySrc.get(id) ?? []) add(e.dst, 'out', e.type);
  return relations;
}

// missingNodes lists the node and its neighbors that are not loaded yet.
export function missingNodes(id: NodeId, index: GraphIndex): NodeId[] {
  return [...new Set([id, ...relationsOf(id, index).keys()])].filter(n => !index.nodes.has(n));
}

// neighborhoodOf returns the filtered and ordered neighbors of a node, or null
// while some of them are not loaded: a partial answer would show wrong totals.
//
// A neighbor with edges both ways stands on the right. The nodes the user has
// walked through keep their side, and node filters do not hide them: otherwise
// the way back would disappear.
export function neighborhoodOf(
  id: NodeId, index: GraphIndex, filters: FocusFilters, walked: Partial<BySide<NodeId>>,
): Neighborhood | null {
  if (!index.edgesLoaded.has(id) || missingNodes(id, index).length > 0) return null;
  const relations = relationsOf(id, index);
  const shown = (types: string[]) =>
    types.filter(t => filters.edgeTypeWhitelist.has(resolveEdgeType(t))).sort(compareEdgeTypes);
  const self = relations.get(id);
  relations.delete(id);

  const sides: Record<Side, Neighbor[]> = { in: [], out: [] };
  const hidden: HiddenNeighbor[] = [];
  for (const [other, all] of relations) {
    const entry = {
      in: filters.traceDirection === 'callees' ? [] : all.in,
      out: filters.traceDirection === 'callers' ? [] : all.out,
    };
    if (entry.in.length + entry.out.length === 0) continue;
    const node = index.nodes.get(other)!;
    const neighbor = { node, in: shown(entry.in), out: shown(entry.out) };
    const isWalked = other === walked.in || other === walked.out;
    const offTypes = neighbor.in.length + neighbor.out.length === 0 ? [...entry.in, ...entry.out] : [];
    const nodeFilters = isWalked ? [] : hiddenAs(node, filters);
    if (offTypes.length + nodeFilters.length === 0) {
      sides[sideOf(neighbor, other, walked)].push(neighbor);
    } else {
      hidden.push({ side: sideOf(entry, other, walked), offTypes, nodeFilters });
    }
  }
  for (const side of SIDES) sides[side].sort(compareOn(side));
  return {
    sides,
    self: self ? shown([...new Set([...self.in, ...self.out])]) : [],
    ...summarize(hidden),
  };
}

// HiddenNeighbor is a neighbor with the reasons why it is not shown: edge kinds
// that are switched off, and names of node filters.
interface HiddenNeighbor { side: Side; offTypes: string[]; nodeFilters: string[] }

function summarize(all: HiddenNeighbor[]): Pick<Neighborhood, 'hidden' | 'offKinds' | 'hiddenBy'> {
  const distinct = (names: string[]) => [...new Set(names)].sort();
  const countOn = (side: Side) => all.filter(n => n.side === side).length;
  const offOnly = all.filter(n => n.nodeFilters.length === 0);
  const others = all.filter(n => n.nodeFilters.length > 0);
  return {
    hidden: { in: countOn('in'), out: countOn('out') },
    offKinds: { count: offOnly.length, types: distinct(offOnly.flatMap(n => n.offTypes)) },
    hiddenBy: distinct(others.flatMap(n => [...n.nodeFilters, ...n.offTypes.map(edgeLabel)])),
  };
}

function hiddenAs(node: GraphNode, filters: FocusFilters): string[] {
  return [
    ...(filters.hiddenNodeKinds.has(node.type ?? '') ? [nodeKindLabel(node.type)] : []),
    ...(filters.excludeTests && isTestPath(node.file_path) ? ['tests'] : []),
  ];
}

function sideOf(relations: Relations, id: NodeId, walked: Partial<BySide<NodeId>>): Side {
  if (relations.in.length === 0) return 'out';
  if (relations.out.length === 0) return 'in';
  return walked.in === id && walked.out !== id ? 'in' : 'out';
}

// focusName is the short name, with a Go receiver in plain form:
// "(*Server).Close" → "Server.Close".
export function focusName(node: GraphNode): string {
  return shortSymbolName(node.qualified_name || node.name || node.id)
    .replace(/^\(\*?([^)]+)\)\./, '$1.');
}

const hasRuntimeEdge = (n: Neighbor): boolean => [...n.in, ...n.out].some(isRuntimeEdge);
const isExternal = (n: Neighbor): boolean => n.node.type === EXTERNAL_KIND;
// leadsOn counts the ways on from a neighbor when the walk keeps its direction.
const leadsOn = ({ node }: Neighbor, side: Side): number =>
  (side === 'in' ? node.in_degree : node.out_degree) ?? 0;
const compareText = (a: string, b: string): number => (a < b ? -1 : Number(a > b));

// SIDE_TITLES names the sides wherever the user reads about them. The words fit
// every edge kind, not only calls.
export const SIDE_TITLES: BySide<string> = { in: 'Incoming', out: 'Outgoing' };

// SIDE_OFF is said of a side that the chosen direction leaves out.
export const SIDE_OFF = 'Turned off in the Trace panel';

// ORDER_RULES says in words what compareOn does. Neighbors that lead on come
// first: a walk that follows the most connected ones instead soon ends in the
// helpers that everything calls.
export const ORDER_RULES: BySide<string> = {
  in: 'Calls and other execution first, then symbols of this project, then those with the most incoming connections.',
  out: 'Calls and other execution first, then symbols of this project, then those with the most outgoing connections.',
};

const compareOn = (side: Side) => (a: Neighbor, b: Neighbor): number =>
  Number(hasRuntimeEdge(b)) - Number(hasRuntimeEdge(a)) ||
  Number(isExternal(a)) - Number(isExternal(b)) ||
  leadsOn(b, side) - leadsOn(a, side) ||
  compareText(focusName(a.node), focusName(b.node)) ||
  compareText(a.node.id, b.node.id);
