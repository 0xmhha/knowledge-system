import type { GraphID } from './edges';

// ShownKinds says which kinds of nodes and edges are drawn, so that the legend
// explains those and no others.
export interface ShownKinds {
  nodes: ReadonlySet<string>;
  edges: ReadonlySet<GraphID>;
}

export const NO_KINDS: ShownKinds = { nodes: new Set(), edges: new Set() };

export const sameItems = <T,>(a: ReadonlySet<T>, b: ReadonlySet<T>): boolean =>
  a.size === b.size && [...a].every(item => b.has(item));

export const sameShownKinds = (a: ShownKinds, b: ShownKinds): boolean =>
  sameItems(a.nodes, b.nodes) && sameItems(a.edges, b.edges);
