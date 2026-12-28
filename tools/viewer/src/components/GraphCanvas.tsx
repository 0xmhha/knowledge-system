'use client';

import { forwardRef, useCallback, useMemo, useRef } from 'react';
import dynamic from 'next/dynamic';
import { useStore } from '@/store/store';
import { useShallow } from 'zustand/react/shallow';
import type { GraphNode, NodeId } from '@/types';
import { useGraphData } from './graph/useGraphData';
import { useGraphCamera, type GraphCanvasHandle } from './graph/useGraphCamera';
import { useGraphSimulation } from './graph/useGraphSimulation';
import { useGraphRenderers } from './graph/useGraphRenderers';

const ForceGraph2D = dynamic(() => import('react-force-graph-2d'), { ssr: false });
const ForceGraph3D = dynamic(() => import('react-force-graph-3d'), { ssr: false });

export type { GraphCanvasHandle };

interface Props {
  onNodeClick: (id: NodeId) => void;
  width: number;
  height: number;
  onEngineStop?: () => void;
}

const GraphCanvas = forwardRef<GraphCanvasHandle, Props>(function GraphCanvas(
  { onNodeClick, onEngineStop, width, height },
  ref,
) {
  const fgRef = useRef<unknown>(null);

  const {
    viewMode, colorMode, fontSize,
    edgeTypeWhitelist, nodeTypeWhitelist,
    dimmedCommunities, isolatedCommunity, dimmedNodes,
  } = useStore(useShallow(s => ({
    viewMode: s.viewMode,
    colorMode: s.colorMode,
    fontSize: s.fontSize,
    edgeTypeWhitelist: s.edgeTypeWhitelist,
    nodeTypeWhitelist: s.nodeTypeWhitelist,
    dimmedCommunities: s.dimmedCommunities,
    isolatedCommunity: s.isolatedCommunity,
    dimmedNodes: s.dimmedNodes,
  })));

  const focusDistance = useStore(s => s.focusDistance);
  const searchHighlightIds = useStore(s => s.searchHighlightIds);

  const {
    graphData, graphDataRef, nodeByIdRef, visibleIds, anchorId, layoutMode,
  } = useGraphData();

  // Reset 3D mesh references on 3D↔2D mode toggle so disposed meshes are dropped.
  // eslint-disable-next-line react-hooks/exhaustive-deps -- viewMode is the reset trigger
  const meshIndex = useMemo(() => new Map<NodeId, import('three').Mesh>(), [viewMode]);

  useGraphCamera({
    ref,
    fgRef,
    viewMode,
    layoutMode,
    anchorId,
    focusDistance,
    nodeCount: graphData.nodes.length,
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
    linkVisibility,
    nodeVisibility,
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
    edgeTypeWhitelist,
    nodeTypeWhitelist,
    dimmedCommunities,
    isolatedCommunity,
    dimmedNodes,
    searchHighlightIds,
    visibleIds,
    focusDistance,
    anchorId,
    meshIndex,
    rippleStartRef,
  });

  const onClick = useCallback((n: GraphNode | { id?: NodeId }) => {
    const id = (n as GraphNode).id;
    if (id) onNodeClick(id);
  }, [onNodeClick]);

  const key = `fg-${viewMode}-${colorMode}`;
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
        cooldownTicks={cooldownTicks}
        cooldownTime={cooldownTime}
        onNodeClick={onClick as never}
        onEngineStop={onEngineStop as never}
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
      backgroundColor="rgba(0,0,0,0)"
      onEngineStop={onEngineStop as never}
      cooldownTicks={cooldownTicks}
      cooldownTime={cooldownTime}
      onNodeClick={onClick as never}
      nodeThreeObject={nodeThreeObject as never}
    />
  );
});

export default GraphCanvas;
