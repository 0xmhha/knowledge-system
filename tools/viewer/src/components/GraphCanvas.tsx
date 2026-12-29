'use client';

import { forwardRef, useCallback, useEffect, useMemo, useRef } from 'react';
import dynamic from 'next/dynamic';
import { useStore } from '@/store/store';
import { TRANSPARENT } from '@/lib/theme';
import { useCanvasText } from '@/lib/useTextSize';
import { useTheme } from '@/lib/useTheme';
import { useShallow } from 'zustand/react/shallow';
import type { GraphNode, NodeId } from '@/types';
import { buildTooltip } from './graph/graphTooltip';
import { useGraphData } from './graph/useGraphData';
import { useGraphCamera, type GraphCanvasHandle } from './graph/useGraphCamera';
import { useGraphSimulation } from './graph/useGraphSimulation';
import { useGraphRenderers } from './graph/useGraphRenderers';
import { useIdleWhenCovered } from './graph/useIdleWhenCovered';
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
  // covered is true while the focus view hides the map.
  covered: boolean;
  // onEngineStop fires when a layout has settled, never for an empty graph.
  onEngineStop?: () => void;
  // onRendered reports how many nodes and edges pass every filter, each time
  // one of the two numbers changes.
  onRendered?: (counts: RenderedCounts) => void;
}

const GraphCanvas = forwardRef<GraphCanvasHandle, Props>(function GraphCanvas(
  { onNodeClick, onEngineStop, onRendered, width, height, covered },
  ref,
) {
  const fgRef = useRef<unknown>(null);

  const {
    viewMode, colorMode,
    edgeTypeWhitelist, hiddenNodeKinds,
    dimmedCommunities, isolatedCommunity,
  } = useStore(useShallow(s => ({
    viewMode: s.viewMode,
    colorMode: s.colorMode,
    edgeTypeWhitelist: s.edgeTypeWhitelist,
    hiddenNodeKinds: s.hiddenNodeKinds,
    dimmedCommunities: s.dimmedCommunities,
    isolatedCommunity: s.isolatedCommunity,
  })));

  const searchHighlightIds = useStore(s => s.searchHighlightIds);
  const theme = useTheme();
  const text = useCanvasText();

  const { graphData, graphDataRef, visibleIds, layoutMode } = useGraphData();

  const { renderedNodeIds, nodeVisibility, linkVisibility, counts } = useRenderedGraph({
    graphData,
    edgeTypeWhitelist,
    hiddenNodeKinds,
    dimmedCommunities,
    isolatedCommunity,
    visibleIds,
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
    renderedNodeIds,
    graphDataRef,
  });

  useGraphSimulation({
    fgRef,
    viewMode,
    colorMode,
    theme,
    text,
    layoutMode,
    nodeCount: graphData.nodes.length,
    searchHighlightIds,
    meshIndex,
  });

  const markedNode = useStore(s =>
    (s.markedId && renderedNodeIds.has(s.markedId) ? s.nodes.get(s.markedId) ?? null : null));

  const {
    linkColor,
    linkWidth,
    linkLineDash,
    linkCanvasObjectMode,
    linkCanvasObject,
    drawNode2D,
    drawMark2D,
    pointerArea2D,
    nodeThreeObject,
  } = useGraphRenderers({
    theme,
    colorMode,
    text,
    dimmedCommunities,
    searchHighlightIds,
    markedNode,
    nodeCount: graphData.nodes.length,
    edgeCount: counts.edges,
    meshIndex,
  });

  const onClick = useCallback((n: GraphNode | { id?: NodeId }) => {
    const id = (n as GraphNode).id;
    if (id) onNodeClick(id);
  }, [onNodeClick]);

  const setSettled = useIdleWhenCovered(fgRef, covered, [graphData, key, layoutMode]);
  const hasNodes = graphData.nodes.length > 0;
  const handleEngineStop = useCallback(() => {
    // The engine also runs, and stops, on the empty canvas while data loads.
    if (!hasNodes) return;
    fitAfterLayout();
    setSettled();
    onEngineStop?.();
  }, [hasNodes, fitAfterLayout, setSettled, onEngineStop]);

  const dagMode = layoutMode === 'dag' ? 'lr' : undefined;
  const isLargeGraph = graphData.nodes.length > 8000;
  const cooldownTicks = isLargeGraph ? 250 : 80;
  const cooldownTime = isLargeGraph ? 6000 : 2500;
  const arrowLength = 6;
  const arrowRelPos = 0.92;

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
        nodeLabel={buildTooltip as never}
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
        onRenderFramePost={drawMark2D}
        backgroundColor={TRANSPARENT}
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
      nodeLabel={buildTooltip as never}
      nodeVisibility={nodeVisibility as never}
      linkVisibility={linkVisibility as never}
      linkColor={linkColor as never}
      linkWidth={0}
      linkOpacity={1}
      backgroundColor={TRANSPARENT}
      onEngineStop={handleEngineStop as never}
      cooldownTicks={cooldownTicks}
      cooldownTime={cooldownTime}
      onNodeClick={onClick as never}
      nodeThreeObject={nodeThreeObject as never}
    />
  );
});

export default GraphCanvas;
