import type { GraphNode } from '@/types';

// NODE_KINDS is the single table for everything the viewer decides by node
// kind: colour, 2D shape, 3D primitive, filter group, and default visibility.
// The ids are the `type` values of the graph API. `lang_kind` ("Go Function")
// is display text and never drives a decision.
//
// Colours keep at least 3:1 contrast against the dark canvas (#15171c) and
// stay apart for red-green colour-blind readers. Shape repeats the same
// information, so colour is never the only cue.

export type NodeShape =
  | 'circle' | 'square' | 'ring' | 'hexagon' | 'triangle'
  | 'bar' | 'diamond' | 'triangle-down' | 'plus';

export type NodePrimitive =
  | 'sphere' | 'box' | 'torus' | 'hex-prism' | 'cone'
  | 'slab' | 'octahedron' | 'tetrahedron' | 'icosahedron';

export type NodeKindGroupID = 'declarations' | 'members' | 'modules' | 'other';

export interface NodeKindSpec {
  id: string;
  label: string;
  color: number;
  shape: NodeShape;
  primitive: NodePrimitive;
  group: NodeKindGroupID;
  defaultVisible: boolean;
}

export const MODULE_KIND = 'module';

// EXTERNAL_KIND marks a symbol of another project that this one uses.
export const EXTERNAL_KIND = 'external';

// Fields, constants, and variables start hidden: they are more than half of
// the symbols of a typical repository and hide the structure of the rest.
export const NODE_KINDS: ReadonlyArray<NodeKindSpec> = [
  { id: 'callable',  label: 'Callable',  color: 0x197ef7, shape: 'circle',        primitive: 'sphere',      group: 'declarations', defaultVisible: true },
  { id: 'type',      label: 'Type',      color: 0xfcae25, shape: 'square',        primitive: 'box',         group: 'declarations', defaultVisible: true },
  { id: 'interface', label: 'Interface', color: 0x01b58e, shape: 'ring',          primitive: 'torus',       group: 'declarations', defaultVisible: true },
  { id: 'field',     label: 'Field',     color: 0xec97fa, shape: 'bar',           primitive: 'slab',        group: 'members',      defaultVisible: false },
  { id: 'constant',  label: 'Constant',  color: 0xc0fc57, shape: 'diamond',       primitive: 'octahedron',  group: 'members',      defaultVisible: false },
  { id: 'variable',  label: 'Variable',  color: 0xa57906, shape: 'triangle-down', primitive: 'tetrahedron', group: 'members',      defaultVisible: false },
  { id: MODULE_KIND, label: 'Module',    color: 0x99f7ff, shape: 'hexagon',       primitive: 'hex-prism',   group: 'modules',      defaultVisible: true },
  { id: EXTERNAL_KIND, label: 'External',  color: 0xc245b2, shape: 'triangle',      primitive: 'cone',        group: 'modules',      defaultVisible: true },
];

// FALLBACK_KIND draws every kind the table does not know. Such nodes are
// visible by default and listed under "Other" in the filter panel, so a kind
// added to the index shows up here before it gets its own row above.
export const FALLBACK_KIND: Readonly<Omit<NodeKindSpec, 'id'>> = {
  label: 'Other kinds', color: 0xb0b3c6, shape: 'plus', primitive: 'icosahedron',
  group: 'other', defaultVisible: true,
};

export interface NodeKindGroup {
  id: NodeKindGroupID;
  label: string;
  description: string;
}

export const NODE_KIND_GROUPS: ReadonlyArray<NodeKindGroup> = [
  { id: 'declarations', label: 'Declarations', description: 'Functions and methods, types, and interfaces' },
  { id: 'members',      label: 'Members',      description: 'Fields, constants, and variables' },
  { id: 'modules',      label: 'Modules',      description: 'Packages and modules, and symbols outside the indexed source' },
  { id: 'other',        label: 'Other',        description: 'Kinds without a dedicated colour and shape' },
];

const KIND_BY_ID: ReadonlyMap<string, NodeKindSpec> = new Map(NODE_KINDS.map(k => [k.id, k]));

export const DEFAULT_HIDDEN_KINDS: ReadonlyArray<string> =
  NODE_KINDS.filter(k => !k.defaultVisible).map(k => k.id);

export function nodeKindSpec(kind: string | undefined): Omit<NodeKindSpec, 'id'> {
  return KIND_BY_ID.get(kind ?? '') ?? FALLBACK_KIND;
}

// nodeKindLabel names a kind for people; an unknown kind keeps its own name.
export function nodeKindLabel(kind: string | undefined): string {
  return KIND_BY_ID.get(kind ?? '')?.label ?? (kind || 'Unknown');
}

// nodeKindText adds the language's own word for the kind: "Callable · Go Function".
export function nodeKindText(node: GraphNode): string {
  const label = nodeKindLabel(node.type);
  return node.lang_kind ? `${label} · ${node.lang_kind}` : label;
}

// SHAPE_PATHS holds each outline as SVG path data around (0, 0), about one unit
// in radius. The 2D canvas and the legend draw from the same data. Fill with
// the even-odd rule: the ring is two nested circles.
export const SHAPE_PATHS: Readonly<Record<NodeShape, string>> = {
  'circle':        'M1 0A1 1 0 1 1-1 0A1 1 0 1 1 1 0Z',
  'square':        'M-.9-.9H.9V.9H-.9Z',
  'ring':          'M1.15 0A1.15 1.15 0 1 1-1.15 0A1.15 1.15 0 1 1 1.15 0ZM.55 0A.55 .55 0 1 1-.55 0A.55 .55 0 1 1 .55 0Z',
  'hexagon':       'M0-1.2L1.04-.6V.6L0 1.2L-1.04 .6V-.6Z',
  'triangle':      'M0-1.2L1.15 .85H-1.15Z',
  'bar':           'M-1.25-.5H1.25V.5H-1.25Z',
  'diamond':       'M0-1.3L.95 0L0 1.3L-.95 0Z',
  'triangle-down': 'M0 1.2L1.15-.85H-1.15Z',
  'plus':          'M-.4-1.15H.4V-.4H1.15V.4H.4V1.15H-.4V.4H-1.15V-.4H-.4Z',
};
