import { EDGE_COLORS, GROUP_COLORS, type ThemedColor } from './theme';

// EDGE_KINDS is the single table for everything the viewer decides by edge
// kind, except the color, which is in EDGE_COLORS. The keys are the names in
// pkg/model's edge kind list; a Go test in pkg/viewerapi fails when that list
// has a kind this table lacks.

// GraphID names one axis of the six-graph model. 'GX' collects the kinds the
// table does not know.
export type GraphID = 'G1' | 'G2' | 'G3' | 'G4' | 'G5' | 'G6' | 'GX';

interface EdgeKindSpec {
  group: GraphID;
  width: number;
  defaultVisible: boolean;
}

const on = (group: GraphID, width = 1): EdgeKindSpec => ({ group, width, defaultVisible: true });
const off = (group: GraphID, width = 1): EdgeKindSpec => ({ group, width, defaultVisible: false });

type EdgeKind = keyof typeof EDGE_COLORS;

// OTHER_EDGE stands in for every edge kind the table does not know, so such
// edges are drawn and counted instead of vanishing.
export const OTHER_EDGE = 'other';

// Kinds that are off by default are the dense ones that would bury the call
// structure (containment, field access, plain references) and the git history.
const EDGE_KINDS: Readonly<Record<EdgeKind, EdgeKindSpec>> = {
  // Structural.
  contains:             off('G1'),
  defines:              on('G1'),
  imports:              on('G1'),
  exports:              off('G1'),
  tests:                off('G1'),

  // Type relations.
  uses_type:            on('G2'),
  instantiates:         on('G2'),
  references:           off('G2'),
  implements:           on('G2', 2),
  extends:              on('G2', 2),
  overrides:            on('G2', 2),
  using_for:            on('G2'),
  // Data access.
  reads_field:          off('G2'),
  writes_field:         off('G2'),
  reads_mapping:        off('G2'),
  writes_mapping:       off('G2'),
  emits_event:          off('G2'),
  // Attached metadata.
  has_modifier:         off('G2'),
  has_decorator:        off('G2'),
  operates_on:          on('G2'),
  governed_by:          on('G2'),
  has_security_pattern: on('G2'),

  // Execution.
  calls:                on('G3'),
  invokes:              on('G3'),
  dispatches_to:        on('G3'),
  registers:            on('G3'),
  handles:              on('G3'),
  runs_func:            on('G3'),
  literal_passed_to:    on('G3'),
  propagates_error:     on('G3'),
  reverts_with:         on('G3'),
  timeout_path:         on('G3'),
  cancellation_path:    on('G3'),
  awaits:               on('G3'),

  // Concurrency.
  spawns:               on('G4'),
  sends_to:             on('G4'),
  recvs_from:           on('G4'),
  closes:               on('G4'),
  triggers:             on('G4'),
  flows_to:             on('G4'),
  acquires_lock:        on('G4'),
  releases_lock:        on('G4'),
  accessed_under_lock:  on('G4'),
  runs_under_lock:      on('G4'),

  // Distributed: double width marks the server side of a connection.
  listens_on:           on('G5', 2),
  handles_message:      on('G5'),
  rpc_calls:            on('G5'),
  http_calls:           on('G5'),
  grpc_listens_on:      on('G5', 2),
  grpc_calls:           on('G5'),
  serves:               on('G5', 2),
  requests:             on('G5'),
  links_to:             on('G5'),
  binds_to:             on('G5', 3),

  // Git history. The index does not produce these kinds today.
  changed_in:           off('G6'),
  blame:                on('G6'),
  has_hunk:             off('G6'),
  adjacent:             off('G6'),
  modifies:             off('G6'),

  [OTHER_EDGE]:         on('GX'),
};

// resolveEdgeType maps an edge type from the API to its key in the table, the
// default set, and the store's edge filter.
export function resolveEdgeType(type: string): EdgeKind {
  return Object.hasOwn(EDGE_KINDS, type) ? type as EdgeKind : OTHER_EDGE;
}

export function edgeColor(type: string): ThemedColor {
  return EDGE_COLORS[resolveEdgeType(type)];
}

export function edgeWidth(type: string): number {
  return EDGE_KINDS[resolveEdgeType(type)].width;
}

// edgeLabel is the edge kind in plain words: "uses type".
export function edgeLabel(type: string): string {
  return type.replaceAll('_', ' ');
}

// Execution, concurrency and distributed calls: what happens when the program
// runs, as opposed to how it is built.
const RUNTIME_GROUPS: ReadonlySet<GraphID> = new Set(['G3', 'G4', 'G5']);

export function isRuntimeEdge(type: string): boolean {
  return RUNTIME_GROUPS.has(edgeToGroup(type));
}

const EDGE_ORDER = Object.keys(EDGE_KINDS) as EdgeKind[];

// compareEdgeTypes orders edge kinds for reading: calls first, then what else
// happens at run time, then the order of the table.
export function compareEdgeTypes(a: string, b: string): number {
  return Number(b === 'calls') - Number(a === 'calls') ||
    Number(isRuntimeEdge(b)) - Number(isRuntimeEdge(a)) ||
    EDGE_ORDER.indexOf(resolveEdgeType(a)) - EDGE_ORDER.indexOf(resolveEdgeType(b)) ||
    (a < b ? -1 : Number(a > b));
}

const DASH_BY_GROUP: Partial<Record<GraphID, ReadonlyArray<number>>> = {
  G2: [6, 3], G4: [2, 2], G5: [6, 2, 2, 2],
};

export const groupDash = (id: GraphID): ReadonlyArray<number> | null => DASH_BY_GROUP[id] ?? null;

export function edgeDash(type: string): ReadonlyArray<number> | null {
  return groupDash(edgeToGroup(type));
}

export const DEFAULT_EDGE_TYPES: ReadonlyArray<string> =
  EDGE_ORDER.filter(t => EDGE_KINDS[t].defaultVisible);

export interface GraphGroupSpec {
  id: GraphID;
  label: string;        // human-readable label (e.g. "Structural")
  description: string;  // tooltip text
  color: ThemedColor;   // header accent
  edges: ReadonlyArray<string>;  // edge kinds belonging to this graph
}

function group(id: GraphID, label: string, color: ThemedColor, description: string): GraphGroupSpec {
  return {
    id, label, color, description,
    edges: EDGE_ORDER.filter(t => EDGE_KINDS[t].group === id),
  };
}

export const GRAPH_GROUPS: ReadonlyArray<GraphGroupSpec> = [
  group('G1', 'Structural', GROUP_COLORS.structural,
    'Code structure: containment, definitions, imports, exports, tests'),
  group('G2', 'Semantic', GROUP_COLORS.semantic,
    'Type and data relations: references, inheritance, field and mapping access, events, modifiers, policies'),
  group('G3', 'Execution', GROUP_COLORS.execution,
    'Calls, interface dispatch, callback registration, error and timeout paths, await points'),
  group('G4', 'Concurrency', GROUP_COLORS.concurrency,
    'Goroutines, channels, mutexes, lock semantics'),
  group('G5', 'Distributed', GROUP_COLORS.distributed,
    'HTTP, gRPC, and message handlers and clients, cross-language bindings'),
  group('G6', 'Temporal', GROUP_COLORS.temporal,
    'Git history: commits, blame, and changed regions'),
];

export const OTHER_GROUP: GraphGroupSpec = group('GX', 'Other', GROUP_COLORS.other,
  'Edge kinds this viewer has no style for');

// graphGroupsFor adds the "Other" group when the index has kinds the table
// does not know.
export function graphGroupsFor(counts: Readonly<Record<string, number>>): ReadonlyArray<GraphGroupSpec> {
  const hasOther = Object.keys(counts).some(t => resolveEdgeType(t) === OTHER_EDGE);
  return hasOther ? [...GRAPH_GROUPS, OTHER_GROUP] : GRAPH_GROUPS;
}

// groupTotals sums the per-kind counts by group. Every kind lands in exactly
// one group, so the totals add up to the edge count of the index.
export function groupTotals(counts: Readonly<Record<string, number>>): ReadonlyMap<GraphID, number> {
  const totals = new Map<GraphID, number>();
  for (const [type, n] of Object.entries(counts)) {
    const id = edgeToGroup(type);
    totals.set(id, (totals.get(id) ?? 0) + n);
  }
  return totals;
}

export function edgeToGroup(type: string): GraphID {
  return EDGE_KINDS[resolveEdgeType(type)].group;
}

// groupHasAllEdges: returns true if every edge in the group is in the
// whitelist (used to render "fully on" group state).
export function groupHasAllEdges(group: GraphGroupSpec, whitelist: ReadonlySet<string>): boolean {
  return group.edges.every(e => whitelist.has(e));
}

// groupHasAnyEdge: returns true if at least one edge in the group is in
// the whitelist (used to render the indeterminate group toggle state).
export function groupHasAnyEdge(group: GraphGroupSpec, whitelist: ReadonlySet<string>): boolean {
  return group.edges.some(e => whitelist.has(e));
}
