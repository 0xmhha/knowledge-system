import { useMemo, useRef, type MutableRefObject } from 'react';
import { useStore } from '@/store/store';
import { resolveEdgeType } from '@/lib/edges';
import type { GraphEdge, GraphNode, NodeId } from '@/types';

export interface GraphDataset {
  nodes: GraphNode[];
  links: GraphEdge[];
}

export interface UseGraphDataResult {
  graphData: GraphDataset;
  graphDataRef: MutableRefObject<GraphDataset>;
  visibleIds: Set<NodeId>;
  layoutMode: 'force' | 'dag';
}

function collect(ids: ReadonlySet<NodeId>, edgeTypes: ReadonlySet<string> | null): GraphDataset {
  const { nodes, edgesBySrc } = useStore.getState();
  const isLink = (e: GraphEdge): boolean =>
    ids.has(e.dst) && (!edgeTypes || edgeTypes.has(resolveEdgeType(e.type)));
  return {
    nodes: [...ids].flatMap(id => nodes.get(id) ?? []),
    links: [...ids].flatMap(id => (edgesBySrc.get(id) ?? []).filter(isLink)),
  };
}

const sameItems = <T,>(a: T[], b: T[]): boolean =>
  a.length === b.length && a.every((item, i) => item === b[i]);

// useGraphData builds the dataset of the map. react-force-graph restarts the
// layout for every new dataset object, so the object changes only with its
// content. In force mode a node that was once on the map stays in the dataset;
// hiding it is left to the visibility callbacks.
//
// The dataset is built when visibleIds changes, not when nodes or edges arrive:
// the focus view loads neighbors that are not part of the map.
export function useGraphData(): UseGraphDataResult {
  const visibleIds = useStore(s => s.visibleIds);
  const layoutMode = useStore(s => s.layoutMode);
  const dagEdgeTypes = useStore(s => (s.layoutMode === 'dag' ? s.edgeTypeWhitelist : null));

  const mapIdsRef = useRef(new Set<NodeId>());
  const graphDataRef = useRef<GraphDataset>({ nodes: [], links: [] });
  const graphData = useMemo(() => {
    const mapIds = mapIdsRef.current;
    for (const id of visibleIds) mapIds.add(id);
    const next = dagEdgeTypes ? collect(visibleIds, dagEdgeTypes) : collect(mapIds, null);
    const last = graphDataRef.current;
    return sameItems(next.nodes, last.nodes) && sameItems(next.links, last.links) ? last : next;
  }, [visibleIds, dagEdgeTypes]);
  graphDataRef.current = graphData;

  return { graphData, graphDataRef, visibleIds, layoutMode };
}
