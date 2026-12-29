import { useCallback, useMemo } from 'react';
import { resolveEdgeType } from '@/lib/edges';
import type { GraphEdge, GraphNode, NodeId } from '@/types';
import type { GraphDataset } from './useGraphData';

export interface RenderedCounts {
  nodes: number;
  edges: number;
}

interface UseRenderedGraphOptions {
  graphData: GraphDataset;
  edgeTypeWhitelist: ReadonlySet<string>;
  hiddenNodeKinds: ReadonlySet<string>;
  dimmedCommunities: ReadonlySet<number>;
  isolatedCommunity: number | null;
  visibleIds: ReadonlySet<NodeId>;
  focusDistance: ReadonlyMap<NodeId, number>;
  anchorId: NodeId | null;
}

// useRenderedGraph decides which nodes and edges of the dataset are drawn.
// The counts and the visibility callbacks share one node set, so the numbers
// cannot differ from the canvas, and an edge never ends at a hidden node.
export function useRenderedGraph({
  graphData,
  edgeTypeWhitelist,
  hiddenNodeKinds,
  dimmedCommunities,
  isolatedCommunity,
  visibleIds,
  focusDistance,
  anchorId,
}: UseRenderedGraphOptions) {
  const renderedNodeIds = useMemo(() => {
    const focusOnly = !anchorId && focusDistance.size > 0;
    const ids = new Set<NodeId>();
    for (const n of graphData.nodes) {
      if (isolatedCommunity != null && n.community_id !== isolatedCommunity) continue;
      if (n.community_id != null && dimmedCommunities.has(n.community_id)) continue;
      if (n.type && hiddenNodeKinds.has(n.type)) continue;
      if (focusOnly ? focusDistance.has(n.id) : visibleIds.has(n.id)) ids.add(n.id);
    }
    return ids;
  }, [graphData, isolatedCommunity, dimmedCommunities, hiddenNodeKinds,
      visibleIds, focusDistance, anchorId]);

  const nodeVisibility = useCallback(
    (node: GraphNode): boolean => renderedNodeIds.has(node.id),
    [renderedNodeIds]);

  const linkVisibility = useCallback(
    (link: GraphEdge): boolean =>
      edgeTypeWhitelist.has(resolveEdgeType(link.type)) &&
      renderedNodeIds.has(link.src) && renderedNodeIds.has(link.dst),
    [edgeTypeWhitelist, renderedNodeIds]);

  const edgeCount = useMemo(
    () => graphData.links.reduce((n, l) => n + (linkVisibility(l) ? 1 : 0), 0),
    [graphData, linkVisibility]);

  const counts = useMemo<RenderedCounts>(
    () => ({ nodes: renderedNodeIds.size, edges: edgeCount }),
    [renderedNodeIds, edgeCount]);

  return { renderedNodeIds, nodeVisibility, linkVisibility, counts };
}
