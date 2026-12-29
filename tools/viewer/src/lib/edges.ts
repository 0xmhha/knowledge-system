// EDGE_KINDS is the single table for everything the viewer decides by edge
// kind. The keys are the names in pkg/model's edge kind list; a Go test in
// pkg/viewerapi fails when that list has a kind this table lacks.

// GraphID names one axis of the six-graph model. 'GX' collects the kinds the
// table does not know.
export type GraphID = 'G1' | 'G2' | 'G3' | 'G4' | 'G5' | 'G6' | 'GX';

interface EdgeKindSpec {
  group: GraphID;
  color: number;
  width: number;
  defaultVisible: boolean;
}

const on = (group: GraphID, color: number, width = 1): EdgeKindSpec =>
  ({ group, color, width, defaultVisible: true });
const off = (group: GraphID, color: number, width = 1): EdgeKindSpec =>
  ({ group, color, width, defaultVisible: false });

// OTHER_EDGE stands in for every edge kind the table does not know, so such
// edges are drawn and counted instead of vanishing.
export const OTHER_EDGE = 'other';

// Kinds that are off by default are the dense ones that would bury the call
// structure (containment, field access, plain references) and the git history.
const EDGE_KINDS: Readonly<Record<string, EdgeKindSpec>> = {
  // Structural: muted, except imports and exports.
  contains:             off('G1', 0x6b7a90),
  defines:              on('G1', 0x7f8fa6),
  imports:              on('G1', 0x64b5f6),
  exports:              off('G1', 0xffb74d),
  tests:                off('G1', 0x8bc34a),

  // Type relations: blue family for inheritance.
  uses_type:            on('G2', 0xb39ddb),
  instantiates:         on('G2', 0x81c784),
  references:           off('G2', 0xbcc6d4),
  implements:           on('G2', 0x66ccff, 2),
  extends:              on('G2', 0x6699ff, 2),
  overrides:            on('G2', 0x3377cc, 2),
  using_for:            on('G2', 0xddaa66),
  // Data access: green reads, red writes.
  reads_field:          off('G2', 0x99ff99),
  writes_field:         off('G2', 0xff9999),
  reads_mapping:        off('G2', 0x66cc99),
  writes_mapping:       off('G2', 0xcc6666),
  emits_event:          off('G2', 0xff7733),
  // Attached metadata.
  has_modifier:         off('G2', 0x66e0e0),
  has_decorator:        off('G2', 0xcc99ff),
  operates_on:          on('G2', 0x9fa8da),
  governed_by:          on('G2', 0xffd180),
  has_security_pattern: on('G2', 0xff8a80),

  // Execution: calls stay the brightest edge on the canvas.
  calls:                on('G3', 0xffffff),
  invokes:              on('G3', 0xffaa00),
  dispatches_to:        on('G3', 0xffd54f),
  registers:            on('G3', 0xdce775),
  handles:              on('G3', 0xffb380),
  runs_func:            on('G3', 0xffe0b2),
  literal_passed_to:    on('G3', 0xc5cae9),
  propagates_error:     on('G3', 0xff6e6e),
  reverts_with:         on('G3', 0xff4081),
  timeout_path:         on('G3', 0xffcc44),
  cancellation_path:    on('G3', 0xff5544),
  awaits:               on('G3', 0x99ccff),

  // Concurrency: magenta for channels and goroutines, red/green for locks.
  spawns:               on('G4', 0xff66cc),
  sends_to:             on('G4', 0xff99cc),
  recvs_from:           on('G4', 0xcc66cc),
  closes:               on('G4', 0xb388ff),
  triggers:             on('G4', 0xf48fb1),
  flows_to:             on('G4', 0xce93d8),
  acquires_lock:        on('G4', 0xff5577),
  releases_lock:        on('G4', 0x55cc77),
  accessed_under_lock:  on('G4', 0xffcc66),
  runs_under_lock:      on('G4', 0xffb74d),

  // Distributed: double width marks the server side of a connection.
  listens_on:           on('G5', 0x44aaff, 2),
  handles_message:      on('G5', 0x44ccaa),
  rpc_calls:            on('G5', 0xff9944),
  http_calls:           on('G5', 0xffaa44),
  grpc_listens_on:      on('G5', 0x9966ff, 2),
  grpc_calls:           on('G5', 0xcc88ff),
  serves:               on('G5', 0x4dd0e1, 2),
  requests:             on('G5', 0xffcc80),
  links_to:             on('G5', 0x80cbc4),
  binds_to:             on('G5', 0xffd700, 3),

  // Git history. The index does not produce these kinds today.
  changed_in:           off('G6', 0x888899),
  blame:                on('G6', 0xaa9988),
  has_hunk:             off('G6', 0x9988aa),
  adjacent:             off('G6', 0x776688),
  modifies:             off('G6', 0xc4945c),

  [OTHER_EDGE]:         on('GX', 0x999999),
};

// resolveEdgeType maps an edge type from the API to its key in the table, the
// default set, and the store's edge filter.
export function resolveEdgeType(type: string): string {
  return Object.hasOwn(EDGE_KINDS, type) ? type : OTHER_EDGE;
}

export function edgeColor(type: string): number {
  return EDGE_KINDS[resolveEdgeType(type)].color;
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

const EDGE_ORDER = Object.keys(EDGE_KINDS);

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

export function edgeDash(type: string): ReadonlyArray<number> | null {
  return DASH_BY_GROUP[edgeToGroup(type)] ?? null;
}

export const DEFAULT_EDGE_TYPES: ReadonlyArray<string> =
  Object.keys(EDGE_KINDS).filter(t => EDGE_KINDS[t].defaultVisible);

export interface GraphGroupSpec {
  id: GraphID;
  label: string;        // human-readable label (e.g. "Structural")
  description: string;  // tooltip text
  color: number;        // header accent
  edges: ReadonlyArray<string>;  // edge kinds belonging to this graph
}

function group(id: GraphID, label: string, color: number, description: string): GraphGroupSpec {
  return {
    id, label, color, description,
    edges: Object.keys(EDGE_KINDS).filter(t => EDGE_KINDS[t].group === id),
  };
}

export const GRAPH_GROUPS: ReadonlyArray<GraphGroupSpec> = [
  group('G1', 'Structural', 0x888888,
    'Code structure: containment, definitions, imports, exports, tests'),
  group('G2', 'Semantic', 0x6699ff,
    'Type and data relations: references, inheritance, field and mapping access, events, modifiers, policies'),
  group('G3', 'Execution', 0xffffff,
    'Calls, interface dispatch, callback registration, error and timeout paths, await points'),
  group('G4', 'Concurrency', 0xff66cc,
    'Goroutines, channels, mutexes, lock semantics'),
  group('G5', 'Distributed', 0x44aaff,
    'HTTP, gRPC, and message handlers and clients, cross-language bindings'),
  group('G6', 'Temporal', 0x888899,
    'Git history: commits, blame, and changed regions'),
];

const OTHER_GROUP: GraphGroupSpec = group('GX', 'Other', 0x999999,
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
