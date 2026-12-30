import { useCallback, useMemo } from 'react';
import { edgeToGroup, resolveEdgeType, type GraphID } from '@/lib/edges';
import type { ShownKinds } from '@/lib/shownKinds';
import type { GraphEdge, GraphNode, NodeId } from '@/types';
import type { GraphDataset } from './useGraphData';

export interface Rendered {
  nodes: number;
  edges: number;
  kinds: ShownKinds;
}

interface UseRenderedGraphOptions {
  graphData: GraphDataset;
  edgeTypeWhitelist: ReadonlySet<string>;
  hiddenNodeKinds: ReadonlySet<string>;
  dimmedCommunities: ReadonlySet<number>;
  isolatedCommunity: number | null;
  visibleIds: ReadonlySet<NodeId>;
}

// useRenderedGraph decides which nodes and edges of the dataset are drawn.
// What it reports and the visibility callbacks share one node set, so the numbers
// cannot differ from the canvas, and an edge never ends at a hidden node.
export function useRenderedGraph({
  graphData,
  edgeTypeWhitelist,
  hiddenNodeKinds,
  dimmedCommunities,
  isolatedCommunity,
  visibleIds,
}: UseRenderedGraphOptions) {
  const renderedNodeIds = useMemo(() => {
    const ids = new Set<NodeId>();
    for (const n of graphData.nodes) {
      if (isolatedCommunity != null && n.community_id !== isolatedCommunity) continue;
      if (n.community_id != null && dimmedCommunities.has(n.community_id)) continue;
      if (n.type && hiddenNodeKinds.has(n.type)) continue;
      if (visibleIds.has(n.id)) ids.add(n.id);
    }
    return ids;
  }, [graphData, isolatedCommunity, dimmedCommunities, hiddenNodeKinds, visibleIds]);

  const nodeVisibility = useCallback(
    (node: GraphNode): boolean => renderedNodeIds.has(node.id),
    [renderedNodeIds]);

  const linkVisibility = useCallback(
    (link: GraphEdge): boolean =>
      edgeTypeWhitelist.has(resolveEdgeType(link.type)) &&
      renderedNodeIds.has(link.src) && renderedNodeIds.has(link.dst),
    [edgeTypeWhitelist, renderedNodeIds]);

  const rendered = useMemo<Rendered>(() => {
    const nodeKinds = new Set<string>();
    for (const n of graphData.nodes) if (renderedNodeIds.has(n.id)) nodeKinds.add(n.type ?? '');
    const edgeKinds = new Set<GraphID>();
    let edges = 0;
    for (const link of graphData.links) {
      if (!linkVisibility(link)) continue;
      edges++;
      edgeKinds.add(edgeToGroup(link.type));
    }
    return { nodes: renderedNodeIds.size, edges, kinds: { nodes: nodeKinds, edges: edgeKinds } };
  }, [graphData, renderedNodeIds, linkVisibility]);

  return { renderedNodeIds, nodeVisibility, linkVisibility, rendered };
}
