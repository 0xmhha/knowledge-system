import { useCallback, useMemo, useRef, type MutableRefObject } from 'react';
import type { ColorMode, GraphEdge, GraphNode, NodeId } from '@/types';
import {
  ALPHA_BY_CONF, SEARCH_HIGHLIGHT_CSS, SEARCH_HIGHLIGHT_HEX, crowdScale,
  nodeColorCss, nodeColorHex, nodeMaterial, nodeMesh, nodeSizeScore,
} from '@/lib/encoding';
import { edgeColor, edgeToGroup, edgeWidth } from '@/lib/edges';
import { drawShape, hexWithAlpha } from './graphShapes';
import { buildTooltip } from './graphTooltip';

// Edges fade as their number grows. At full strength thousands of them merge
// into one bright area that covers the nodes.
const MAX_EDGE_ALPHA = 0.85;
const MIN_EDGE_ALPHA = 0.08;
const EDGE_ALPHA_SCALE = 12;
const DIMMED_EDGE_ALPHA = 0.05;

// Radius of an unconnected node in graph units, and the smallest radius it may
// have on screen in 2D. All nodes grow by the same factor, so hubs stay larger.
const BASE_RADIUS = 3;
const MIN_SCREEN_RADIUS = 2.2;

function radius2D(node: GraphNode, globalScale: number): number {
  const r = BASE_RADIUS + Math.log10(nodeSizeScore(node) + 1) * 1.5;
  return r * Math.max(1, MIN_SCREEN_RADIUS / (BASE_RADIUS * globalScale));
}

interface UseGraphRenderersOptions {
  colorMode: ColorMode;
  fontSize: number;
  dimmedCommunities: Set<number>;
  dimmedNodes: Set<NodeId>;
  searchHighlightIds: Set<NodeId>;
  focusDistance: Map<NodeId, number>;
  nodeCount: number;
  edgeCount: number;
  meshIndex: Map<NodeId, import('three').Mesh>;
  rippleStartRef: MutableRefObject<number | null>;
}

export function useGraphRenderers({
  colorMode,
  fontSize,
  dimmedCommunities,
  dimmedNodes,
  searchHighlightIds,
  focusDistance,
  nodeCount,
  edgeCount,
  meshIndex,
  rippleStartRef,
}: UseGraphRenderersOptions) {
  // Refs keep nodeThreeObject identity stable across dim/search changes (P4).
  const dimmedNodesRef = useRef(dimmedNodes);
  dimmedNodesRef.current = dimmedNodes;
  const searchHighlightRef = useRef(searchHighlightIds);
  searchHighlightRef.current = searchHighlightIds;

  const crowdAlpha = Math.max(MIN_EDGE_ALPHA,
    Math.min(MAX_EDGE_ALPHA, EDGE_ALPHA_SCALE / Math.sqrt(Math.max(1, edgeCount))));
  const edgeAlpha = useCallback((e: GraphEdge): number => {
    if (dimmedNodes.has(e.src) || dimmedNodes.has(e.dst)) return DIMMED_EDGE_ALPHA;
    // Edges around the selected node stay readable in a crowded graph.
    if (focusDistance.has(e.src) && focusDistance.has(e.dst)) return MAX_EDGE_ALPHA;
    return crowdAlpha;
  }, [dimmedNodes, focusDistance, crowdAlpha]);

  const linkColor = useCallback(
    (e: GraphEdge): string => hexWithAlpha(edgeColor(e.type), edgeAlpha(e)),
    [edgeAlpha]);

  const linkWidth = useCallback((e: GraphEdge): number => {
    const base = edgeWidth(e.type);
    if (dimmedNodes.size > 0 &&
        (dimmedNodes.has(e.src) || dimmedNodes.has(e.dst))) {
      return 0.25;
    }
    return base;
  }, [dimmedNodes]);

  const linkLineDash = useCallback((e: GraphEdge): number[] | null => {
    const g = edgeToGroup(e.type);
    switch (g) {
      case 'G2': return [6, 3];
      case 'G4': return [2, 2];
      case 'G5': return [6, 2, 2, 2];
      default:   return null;
    }
  }, []);

  const linkCanvasObjectMode = useMemo(() => (() => 'after') as never, []);
  const linkCanvasObject = useCallback(((
    link: GraphEdge & {
      source?: GraphNode; target?: GraphNode;
      __gradKey?: string; __grad?: CanvasGradient;
    },
    ctx: CanvasRenderingContext2D,
  ) => {
    const a = link.source, b = link.target;
    if (!a || !b || a.x == null || b.x == null || a.y == null || b.y == null) return;
    const srcAlpha = edgeAlpha(link);
    if (srcAlpha <= DIMMED_EDGE_ALPHA) return;
    const baseHex = edgeColor(link.type);
    const key = `${a.x | 0},${a.y | 0},${b.x | 0},${b.y | 0},${baseHex},${srcAlpha.toFixed(2)}`;
    let grad = link.__grad;
    if (!grad || link.__gradKey !== key) {
      grad = ctx.createLinearGradient(a.x, a.y, b.x, b.y);
      grad.addColorStop(0, hexWithAlpha(baseHex, srcAlpha));
      grad.addColorStop(1, hexWithAlpha(baseHex, 0));
      link.__gradKey = key;
      link.__grad = grad;
    }
    ctx.save();
    ctx.strokeStyle = grad;
    ctx.lineWidth = linkWidth(link) * 1.6;
    ctx.setLineDash([]);
    ctx.beginPath();
    ctx.moveTo(a.x, a.y);
    ctx.lineTo(b.x, b.y);
    ctx.stroke();
    ctx.restore();
  }) as never, [edgeAlpha, linkWidth]);

  const drawNode2D = useCallback((node: GraphNode, ctx: CanvasRenderingContext2D, globalScale: number) => {
    let r = radius2D(node, globalScale);
    const start = rippleStartRef.current;
    if (start != null) {
      const elapsed = performance.now() - start;
      if (elapsed <= 700) {
        const d = focusDistance.get(node.id);
        if (d != null) {
          const e2 = elapsed - d * 50;
          if (e2 >= 0 && e2 <= 350) {
            const t = e2 / 350;
            r *= 1 + 0.25 * Math.sin(t * Math.PI);
          }
        }
      }
    }
    const dimmedByCommunity = node.community_id != null && dimmedCommunities.has(node.community_id);
    const dimmedByImpact = dimmedNodes.has(node.id);
    const baseAlpha = ALPHA_BY_CONF[node.confidence ?? ''] ?? 1;
    const op = dimmedByCommunity ? 0.18 : (dimmedByImpact ? 0.2 : baseAlpha);
    ctx.globalAlpha = op;
    ctx.fillStyle = searchHighlightIds.has(node.id)
      ? SEARCH_HIGHLIGHT_CSS
      : nodeColorCss(node, colorMode);
    const cx = node.x ?? 0;
    const cy = node.y ?? 0;
    drawShape(ctx, node.type, cx, cy, r);
    const dist = focusDistance.get(node.id);
    if (dist === 0) {
      ctx.globalAlpha = 1;
      const ringR = r + 4 / globalScale;
      ctx.strokeStyle = '#00ddff';
      ctx.lineWidth = 3 / globalScale;
      ctx.beginPath();
      ctx.arc(node.x ?? 0, node.y ?? 0, ringR, 0, 2 * Math.PI);
      ctx.stroke();
      ctx.strokeStyle = '#ffffff';
      ctx.lineWidth = 1 / globalScale;
      ctx.beginPath();
      ctx.arc(node.x ?? 0, node.y ?? 0, ringR - 2 / globalScale, 0, 2 * Math.PI);
      ctx.stroke();
    } else if (dist === 1) {
      ctx.globalAlpha = 0.7;
      ctx.strokeStyle = '#7ab8ff';
      ctx.lineWidth = 1.2 / globalScale;
      ctx.beginPath();
      ctx.arc(node.x ?? 0, node.y ?? 0, r + 2 / globalScale, 0, 2 * Math.PI);
      ctx.stroke();
    }
    ctx.globalAlpha = 1;
    const inFocusBall = dist !== undefined;
    const deg = (node.in_degree ?? 0) + (node.out_degree ?? 0);
    if (inFocusBall || (globalScale > 1.5 && deg > 5)) {
      const fontPx = Math.max(8, (10 * fontSize) / globalScale);
      ctx.font = `${fontPx}px ui-monospace, monospace`;
      ctx.fillStyle = inFocusBall ? '#e6e7e9' : '#9aa';
      ctx.textAlign = 'center';
      ctx.fillText(node.name ?? '', node.x ?? 0, (node.y ?? 0) - r - 2);
    }
  }, [colorMode, fontSize, dimmedCommunities, dimmedNodes, focusDistance, searchHighlightIds, rippleStartRef]);

  const pointerArea2D = useCallback((
    node: GraphNode, color: string, ctx: CanvasRenderingContext2D, globalScale: number,
  ) => {
    const r = radius2D(node, globalScale);
    ctx.fillStyle = color;
    ctx.beginPath();
    ctx.arc(node.x ?? 0, node.y ?? 0, r + 3 / globalScale, 0, 2 * Math.PI);
    ctx.fill();
  }, []);

  const tooltip = useCallback(
    (node: GraphNode): string => buildTooltip(node, focusDistance, fontSize),
    [focusDistance, fontSize],
  );

  const crowd = crowdScale(nodeCount);
  const nodeThreeObject = useCallback((node: GraphNode) => {
    const m = nodeMesh(node, colorMode, crowd);
    meshIndex.set(node.id, m);
    const baseAlpha = ALPHA_BY_CONF[node.confidence ?? ''] ?? 1;
    const op = dimmedNodesRef.current.has(node.id) ? 0.2 * baseAlpha : baseAlpha;
    const hex = searchHighlightRef.current.has(node.id)
      ? SEARCH_HIGHLIGHT_HEX
      : nodeColorHex(node, colorMode);
    m.material = nodeMaterial(hex, op);
    return m;
  }, [colorMode, crowd, meshIndex]);

  return {
    linkColor,
    linkWidth,
    linkLineDash,
    linkCanvasObjectMode,
    linkCanvasObject,
    drawNode2D,
    pointerArea2D,
    tooltip,
    nodeThreeObject,
  };
}
