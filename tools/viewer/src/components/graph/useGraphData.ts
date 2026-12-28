import { useMemo, useRef, type MutableRefObject } from 'react';
import { useStore } from '@/store/store';
import { EDGE_STYLE } from '@/lib/edges';
import type { GraphEdge, GraphNode, NodeId } from '@/types';

export interface GraphDataset {
  nodes: GraphNode[];
  links: GraphEdge[];
}

export interface UseGraphDataResult {
  graphData: GraphDataset;
  graphDataRef: MutableRefObject<GraphDataset | null>;
  nodeByIdRef: MutableRefObject<Map<NodeId, GraphNode>>;
  visibleIds: Set<NodeId>;
  anchorId: NodeId | null;
  layoutMode: 'force' | 'dag';
}

// P2 (perf): keep fullData identity stable across visibility toggles so
// react-force-graph does not re-ingest the dataset or restart the d3
// simulation. Anchored navigation and global DAG mode build scoped subsets
// because DAG level assignment depends on the visible/allowed subgraph.
// Selectors remain split so zustand's Object.is bail-out stays intact.
export function useGraphData(): UseGraphDataResult {
  const graphDataRef = useRef<GraphDataset | null>(null);

  const visibleIds = useStore(s => s.visibleIds);
  const allNodes = useStore(s => s.nodes);
  const edgesBySrc = useStore(s => s.edgesBySrc);
  const anchorId = useStore(s => s.anchorId);
  const layoutMode = useStore(s => s.layoutMode);
  const edgeTypeWhitelistForDag = useStore(s => s.edgeTypeWhitelist);

  const fullData = useMemo(() => {
    const nodes = [...allNodes.values()];
    const links: GraphEdge[] = [];
    for (const outs of edgesBySrc.values()) {
      for (const e of outs) {
        if (allNodes.has(e.src) && allNodes.has(e.dst)) links.push(e);
      }
    }
    return { nodes, links };
  }, [allNodes, edgesBySrc]);

  const anchoredData = useMemo(() => {
    if (!anchorId) return null;
    const nodes: GraphNode[] = [];
    for (const id of visibleIds) {
      const n = allNodes.get(id);
      if (n) nodes.push(n);
    }
    const links: GraphEdge[] = [];
    for (const id of visibleIds) {
      const outs = edgesBySrc.get(id);
      if (!outs) continue;
      for (const e of outs) if (visibleIds.has(e.dst)) links.push(e);
    }
    return { nodes, links };
  }, [anchorId, visibleIds, allNodes, edgesBySrc]);

  const dagData = useMemo(() => {
    if (layoutMode !== 'dag' || anchorId) return null;
    const nodes: GraphNode[] = [];
    for (const id of visibleIds) {
      const n = allNodes.get(id);
      if (n) nodes.push(n);
    }
    const links: GraphEdge[] = [];
    for (const id of visibleIds) {
      const outs = edgesBySrc.get(id);
      if (!outs) continue;
      for (const e of outs) {
        if (!visibleIds.has(e.dst)) continue;
        if (EDGE_STYLE[e.type]?.hidden) continue;
        if (!edgeTypeWhitelistForDag.has(e.type)) continue;
        links.push(e);
      }
    }
    return { nodes, links };
  }, [layoutMode, anchorId, visibleIds, allNodes, edgesBySrc, edgeTypeWhitelistForDag]);

  const graphData = anchoredData ?? dagData ?? fullData;
  graphDataRef.current = graphData;

  const nodeByIdRef = useRef<Map<NodeId, GraphNode>>(new Map());
  nodeByIdRef.current = useMemo(() => {
    const m = new Map<NodeId, GraphNode>();
    for (const n of graphData.nodes) m.set(n.id, n);
    return m;
  }, [graphData]);

  return { graphData, graphDataRef, nodeByIdRef, visibleIds, anchorId, layoutMode };
}
