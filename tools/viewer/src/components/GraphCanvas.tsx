'use client';

import { forwardRef, useCallback, useEffect, useMemo, useRef } from 'react';
import dynamic from 'next/dynamic';
import { useStore } from '@/store/store';
import { useShallow } from 'zustand/react/shallow';
import type { GraphNode, NodeId } from '@/types';
import { useGraphData } from './graph/useGraphData';
import { useGraphCamera, type GraphCanvasHandle } from './graph/useGraphCamera';
import { useGraphSimulation } from './graph/useGraphSimulation';
import { useGraphRenderers } from './graph/useGraphRenderers';
import { useRenderedGraph, type RenderedCounts } from './graph/useRenderedGraph';

const ForceGraph2D = dynamic(() => import('react-force-graph-2d'), { ssr: false });
const ForceGraph3D = dynamic(() => import('react-force-graph-3d'), { ssr: false });

export type { GraphCanvasHandle, RenderedCounts };

// MAX_ZOOM_2D stops zoom-to-fit from blowing up a graph of a few nodes.
const MAX_ZOOM_2D = 12;

interface Props {
  onNodeClick: (id: NodeId) => void;
  width: number;
  height: number;
  // onEngineStop fires when a layout has settled, never for an empty graph.
  onEngineStop?: () => void;
  // onRendered reports how many nodes and edges pass every filter, each time
  // one of the two numbers changes.
  onRendered?: (counts: RenderedCounts) => void;
}

const GraphCanvas = forwardRef<GraphCanvasHandle, Props>(function GraphCanvas(
  { onNodeClick, onEngineStop, onRendered, width, height },
  ref,
) {
  const fgRef = useRef<unknown>(null);

  const {
    viewMode, colorMode, fontSize,
    edgeTypeWhitelist, hiddenNodeKinds,
    dimmedCommunities, isolatedCommunity, dimmedNodes,
  } = useStore(useShallow(s => ({
    viewMode: s.viewMode,
    colorMode: s.colorMode,
    fontSize: s.fontSize,
    edgeTypeWhitelist: s.edgeTypeWhitelist,
    hiddenNodeKinds: s.hiddenNodeKinds,
    dimmedCommunities: s.dimmedCommunities,
    isolatedCommunity: s.isolatedCommunity,
    dimmedNodes: s.dimmedNodes,
  })));

  const focusDistance = useStore(s => s.focusDistance);
  const searchHighlightIds = useStore(s => s.searchHighlightIds);

  const {
    graphData, graphDataRef, nodeByIdRef, visibleIds, anchorId, layoutMode,
  } = useGraphData();

  const { renderedNodeIds, nodeVisibility, linkVisibility, counts } = useRenderedGraph({
    graphData,
    edgeTypeWhitelist,
    hiddenNodeKinds,
    dimmedCommunities,
    isolatedCommunity,
    visibleIds,
    focusDistance,
    anchorId,
  });

  useEffect(() => { onRendered?.(counts); }, [onRendered, counts]);

  // Reset 3D mesh references on 3D↔2D mode toggle so disposed meshes are dropped.
  // eslint-disable-next-line react-hooks/exhaustive-deps -- viewMode is the reset trigger
  const meshIndex = useMemo(() => new Map<NodeId, import('three').Mesh>(), [viewMode]);

  const key = `fg-${viewMode}-${colorMode}`;
  const { fitAfterLayout } = useGraphCamera({
    ref,
    fgRef,
    mountKey: key,
    viewMode,
    layoutMode,
    anchorId,
    focusDistance,
    renderedNodeIds,
    graphDataRef,
    nodeByIdRef,
  });

  const { rippleStartRef } = useGraphSimulation({
    fgRef,
    viewMode,
    colorMode,
    layoutMode,
    nodeCount: graphData.nodes.length,
    focusDistance,
    dimmedNodes,
    searchHighlightIds,
    meshIndex,
  });

  const {
    linkColor,
    linkWidth,
    linkLineDash,
    linkCanvasObjectMode,
    linkCanvasObject,
    drawNode2D,
    pointerArea2D,
    tooltip,
    nodeThreeObject,
  } = useGraphRenderers({
    colorMode,
    fontSize,
    dimmedCommunities,
    dimmedNodes,
    searchHighlightIds,
    focusDistance,
    nodeCount: graphData.nodes.length,
    edgeCount: counts.edges,
    meshIndex,
    rippleStartRef,
  });

  const onClick = useCallback((n: GraphNode | { id?: NodeId }) => {
    const id = (n as GraphNode).id;
    if (id) onNodeClick(id);
  }, [onNodeClick]);

  const hasNodes = graphData.nodes.length > 0;
  const handleEngineStop = useCallback(() => {
    // The engine also runs, and stops, on the empty canvas while data loads.
    if (!hasNodes) return;
    fitAfterLayout();
    onEngineStop?.();
  }, [hasNodes, fitAfterLayout, onEngineStop]);

  const dagMode = (anchorId || layoutMode === 'dag') ? 'lr' : undefined;
  const isLargeGraph = graphData.nodes.length > 8000;
  const cooldownTicks = isLargeGraph ? 250 : 80;
  const cooldownTime = isLargeGraph ? 6000 : 2500;
  const arrowLength = 6;
  const arrowRelPos = 0.92;
  const rich3D = !!anchorId && graphData.links.length <= 4000;

  if (viewMode === '2d') {
    return (
      <ForceGraph2D
        key={key}
        ref={fgRef as never}
        width={width}
        height={height}
        graphData={graphData}
        linkSource="src"
        linkTarget="dst"
        dagMode={dagMode as never}
        dagLevelDistance={120}
        onDagError={(() => 'remove') as never}
        nodeLabel={tooltip as never}
        nodeVisibility={nodeVisibility as never}
        linkVisibility={linkVisibility as never}
        linkColor={linkColor as never}
        linkWidth={linkWidth as never}
        linkLineDash={linkLineDash as never}
        linkDirectionalArrowLength={arrowLength}
        linkDirectionalArrowRelPos={arrowRelPos}
        linkCanvasObject={linkCanvasObject}
        linkCanvasObjectMode={linkCanvasObjectMode}
        nodeCanvasObject={drawNode2D as never}
        nodePointerAreaPaint={pointerArea2D as never}
        backgroundColor="rgba(0,0,0,0)"
        maxZoom={MAX_ZOOM_2D}
        cooldownTicks={cooldownTicks}
        cooldownTime={cooldownTime}
        onNodeClick={onClick as never}
        onEngineStop={handleEngineStop as never}
      />
    );
  }

  return (
    <ForceGraph3D
      key={key}
      ref={fgRef as never}
      width={width}
      height={height}
      graphData={graphData}
      linkSource="src"
      linkTarget="dst"
      controlType="orbit"
      dagMode={dagMode as never}
      dagLevelDistance={120}
      onDagError={(() => 'remove') as never}
      nodeLabel={tooltip as never}
      nodeVisibility={nodeVisibility as never}
      linkVisibility={linkVisibility as never}
      linkColor={linkColor as never}
      linkWidth={rich3D ? (linkWidth as never) : 0}
      linkDirectionalArrowLength={rich3D ? arrowLength : 0}
      linkDirectionalArrowRelPos={arrowRelPos}
      linkOpacity={1}
      backgroundColor="rgba(0,0,0,0)"
      onEngineStop={handleEngineStop as never}
      cooldownTicks={cooldownTicks}
      cooldownTime={cooldownTime}
      onNodeClick={onClick as never}
      nodeThreeObject={nodeThreeObject as never}
    />
  );
});

export default GraphCanvas;
