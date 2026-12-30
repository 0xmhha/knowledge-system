import { useCallback, useEffect, useMemo, useRef } from 'react';
import type { ColorMode, GraphEdge, GraphNode, NodeId } from '@/types';
import {
  ALPHA_BY_CONF, crowdScale, nodeMesh, nodeSizeScore, paintedColor,
} from '@/lib/encoding';
import { edgeColor, edgeDash, edgeWidth } from '@/lib/edges';
import { withAlpha } from '@/lib/theme';
import type { CanvasTheme } from '@/lib/useTheme';
import { drawShape } from './graphShapes';
import { createMark, drawMark, paintMark } from './selectionMark';
import { buildTooltip } from './graphTooltip';

// Edges fade as their number grows. At full strength thousands of them merge
// into one bright area that covers the nodes.
const MAX_EDGE_ALPHA = 0.85;
const MIN_EDGE_ALPHA = 0.08;
const EDGE_ALPHA_SCALE = 12;

// Radius of an unconnected node in graph units, and the smallest radius it may
// have on screen in 2D. All nodes grow by the same factor, so hubs stay larger.
const BASE_RADIUS = 3;
const MIN_SCREEN_RADIUS = 2.2;

function radius2D(node: GraphNode, globalScale: number): number {
  const r = BASE_RADIUS + Math.log10(nodeSizeScore(node) + 1) * 1.5;
  return r * Math.max(1, MIN_SCREEN_RADIUS / (BASE_RADIUS * globalScale));
}

interface UseGraphRenderersOptions {
  theme: CanvasTheme;
  colorMode: ColorMode;
  fontSize: number;
  dimmedCommunities: Set<number>;
  searchHighlightIds: Set<NodeId>;
  // markedNode is the node with a ring, when it is drawn.
  markedNode: GraphNode | null;
  nodeCount: number;
  edgeCount: number;
  meshIndex: Map<NodeId, import('three').Mesh>;
}

export function useGraphRenderers({
  theme,
  colorMode,
  fontSize,
  dimmedCommunities,
  searchHighlightIds,
  markedNode,
  nodeCount,
  edgeCount,
  meshIndex,
}: UseGraphRenderersOptions) {
  // Refs keep nodeThreeObject identity stable across search, mark, and theme
  // changes. A new one would build every 3D object anew.
  const searchHighlightRef = useRef(searchHighlightIds);
  searchHighlightRef.current = searchHighlightIds;
  const themeRef = useRef(theme);
  themeRef.current = theme;

  const edgeAlpha = Math.max(MIN_EDGE_ALPHA,
    Math.min(MAX_EDGE_ALPHA, EDGE_ALPHA_SCALE / Math.sqrt(Math.max(1, edgeCount))));

  const linkColor = useCallback(
    (e: GraphEdge): string => withAlpha(edgeColor(e.type)[theme.name], edgeAlpha),
    [edgeAlpha, theme]);

  const linkWidth = useCallback((e: GraphEdge) => edgeWidth(e.type), []);

  const linkLineDash = useCallback((e: GraphEdge) => edgeDash(e.type), []);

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
    const color = edgeColor(link.type)[theme.name];
    const key = `${a.x | 0},${a.y | 0},${b.x | 0},${b.y | 0},${color},${edgeAlpha.toFixed(2)}`;
    let grad = link.__grad;
    if (!grad || link.__gradKey !== key) {
      grad = ctx.createLinearGradient(a.x, a.y, b.x, b.y);
      grad.addColorStop(0, withAlpha(color, edgeAlpha));
      grad.addColorStop(1, withAlpha(color, 0));
      link.__gradKey = key;
      link.__grad = grad;
    }
    ctx.save();
    ctx.strokeStyle = grad;
    ctx.lineWidth = edgeWidth(link.type) * 1.6;
    ctx.setLineDash([]);
    ctx.beginPath();
    ctx.moveTo(a.x, a.y);
    ctx.lineTo(b.x, b.y);
    ctx.stroke();
    ctx.restore();
  }) as never, [edgeAlpha, theme]);

  const drawNode2D = useCallback((node: GraphNode, ctx: CanvasRenderingContext2D, globalScale: number) => {
    const r = radius2D(node, globalScale);
    const dimmedByCommunity = node.community_id != null && dimmedCommunities.has(node.community_id);
    ctx.globalAlpha = dimmedByCommunity ? 0.18 : ALPHA_BY_CONF[node.confidence ?? ''] ?? 1;
    ctx.fillStyle = paintedColor(node, colorMode, searchHighlightIds.has(node.id), theme);
    const cx = node.x ?? 0;
    const cy = node.y ?? 0;
    drawShape(ctx, node.type, cx, cy, r);
    ctx.globalAlpha = 1;
    const isMarked = node === markedNode;
    const deg = (node.in_degree ?? 0) + (node.out_degree ?? 0);
    if (isMarked || (globalScale > 1.5 && deg > 5)) {
      const fontPx = Math.max(8, (10 * fontSize) / globalScale);
      ctx.font = `${fontPx}px ui-monospace, monospace`;
      ctx.fillStyle = isMarked ? theme.ui.text : theme.ui.sub;
      ctx.textAlign = 'center';
      ctx.fillText(node.name ?? '', node.x ?? 0, (node.y ?? 0) - r - 2);
    }
  }, [colorMode, fontSize, dimmedCommunities, markedNode, searchHighlightIds, theme]);

  const drawMark2D = useCallback((ctx: CanvasRenderingContext2D, globalScale: number) => {
    if (markedNode) drawMark(ctx, markedNode, radius2D(markedNode, globalScale), globalScale, theme);
  }, [markedNode, theme]);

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
    (node: GraphNode): string => buildTooltip(node, fontSize),
    [fontSize],
  );

  const mark = useMemo(() => createMark(), []);
  useEffect(() => paintMark(mark, theme), [mark, theme]);
  const markedIdRef = useRef<NodeId | null>(null);
  markedIdRef.current = markedNode?.id ?? null;
  useEffect(() => {
    mark.removeFromParent();
    if (markedNode) meshIndex.get(markedNode.id)?.add(mark);
  }, [mark, markedNode, meshIndex]);

  const crowd = crowdScale(nodeCount);
  const nodeThreeObject = useCallback((node: GraphNode) => {
    const isFound = searchHighlightRef.current.has(node.id);
    const m = nodeMesh(node, paintedColor(node, colorMode, isFound, themeRef.current), crowd);
    meshIndex.set(node.id, m);
    if (node.id === markedIdRef.current) m.add(mark);
    return m;
  }, [colorMode, crowd, mark, meshIndex]);

  return {
    linkColor,
    linkWidth,
    linkLineDash,
    linkCanvasObjectMode,
    linkCanvasObject,
    drawNode2D,
    drawMark2D,
    pointerArea2D,
    tooltip,
    nodeThreeObject,
  };
}
