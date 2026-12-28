import { useCallback, useMemo, useRef, type MutableRefObject } from 'react';
import type { ColorMode, GraphEdge, GraphNode, NodeId } from '@/types';
import {
  ALPHA_BY_CONF, SEARCH_HIGHLIGHT_CSS, SEARCH_HIGHLIGHT_HEX,
  nodeColorCss, nodeColorHex, nodeMaterial, nodeMesh, nodeSizeScore,
} from '@/lib/encoding';
import { EDGE_STYLE, edgeToGroup } from '@/lib/edges';
import { drawShape, hexAtBrightness } from './graphShapes';
import { buildTooltip } from './graphTooltip';

interface UseGraphRenderersOptions {
  colorMode: ColorMode;
  fontSize: number;
  edgeTypeWhitelist: Set<string>;
  nodeTypeWhitelist: Set<string>;
  dimmedCommunities: Set<number>;
  isolatedCommunity: number | null;
  dimmedNodes: Set<NodeId>;
  searchHighlightIds: Set<NodeId>;
  visibleIds: Set<NodeId>;
  focusDistance: Map<NodeId, number>;
  anchorId: NodeId | null;
  meshIndex: Map<NodeId, import('three').Mesh>;
  rippleStartRef: MutableRefObject<number | null>;
}

export function useGraphRenderers({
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
}: UseGraphRenderersOptions) {
  // Refs keep nodeThreeObject identity stable across dim/search changes (P4).
  const dimmedNodesRef = useRef(dimmedNodes);
  dimmedNodesRef.current = dimmedNodes;
  const searchHighlightRef = useRef(searchHighlightIds);
  searchHighlightRef.current = searchHighlightIds;

  const linkVisibility = useCallback((link: GraphEdge): boolean => {
    if (EDGE_STYLE[link.type]?.hidden) return false;
    if (!edgeTypeWhitelist.has(link.type)) return false;
    if (!anchorId && focusDistance.size > 0) {
      return focusDistance.has(link.src) && focusDistance.has(link.dst);
    }
    return visibleIds.has(link.src) && visibleIds.has(link.dst);
  }, [edgeTypeWhitelist, visibleIds, focusDistance, anchorId]);

  const nodeVisibility = useCallback((node: GraphNode): boolean => {
    if (isolatedCommunity != null && node.community_id !== isolatedCommunity) return false;
    if (node.community_id != null && dimmedCommunities.has(node.community_id)) return false;
    if (node.type && !nodeTypeWhitelist.has(node.type)) return false;
    if (!anchorId && focusDistance.size > 0) return focusDistance.has(node.id);
    return visibleIds.has(node.id);
  }, [isolatedCommunity, dimmedCommunities, nodeTypeWhitelist, visibleIds, focusDistance, anchorId]);

  const linkColor = useCallback((e: GraphEdge): string => {
    const base = EDGE_STYLE[e.type]?.color ?? 0x999999;
    const dimmed = dimmedNodes.size > 0 &&
      (dimmedNodes.has(e.src) || dimmedNodes.has(e.dst));
    return hexAtBrightness(base, dimmed ? 0.2 : 1.0);
  }, [dimmedNodes]);

  const linkWidth = useCallback((e: GraphEdge): number => {
    const base = EDGE_STYLE[e.type]?.width ?? 1;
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
    const dimmed = dimmedNodes.size > 0 &&
      (dimmedNodes.has(link.src) || dimmedNodes.has(link.dst));
    const brightness = dimmed ? 0.2 : 1.0;
    if (brightness < 0.3) return;
    const baseHex = EDGE_STYLE[link.type]?.color ?? 0x999999;
    const r = (baseHex >> 16) & 0xff;
    const g = (baseHex >> 8) & 0xff;
    const bl = baseHex & 0xff;
    const srcAlpha = 0.85 * brightness;
    const key = `${a.x | 0},${a.y | 0},${b.x | 0},${b.y | 0},${baseHex},${srcAlpha.toFixed(2)}`;
    let grad = link.__grad;
    if (!grad || link.__gradKey !== key) {
      grad = ctx.createLinearGradient(a.x, a.y, b.x, b.y);
      grad.addColorStop(0, `rgba(${r},${g},${bl},${srcAlpha})`);
      grad.addColorStop(1, `rgba(${r},${g},${bl},0)`);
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
  }) as never, [dimmedNodes, linkWidth]);

  const drawNode2D = useCallback((node: GraphNode, ctx: CanvasRenderingContext2D, globalScale: number) => {
    let r = 3 + Math.log10(nodeSizeScore(node) + 1) * 1.5;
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
    const rr = Math.max(2, r);
    drawShape(ctx, node.type, cx, cy, rr);
    const dist = focusDistance.get(node.id);
    if (dist === 0) {
      ctx.globalAlpha = 1;
      const ringR = Math.max(2, r) + 4 / globalScale;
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
      ctx.arc(node.x ?? 0, node.y ?? 0, Math.max(2, r) + 2 / globalScale, 0, 2 * Math.PI);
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

  const pointerArea2D = useCallback((node: GraphNode, color: string, ctx: CanvasRenderingContext2D) => {
    const r = Math.max(4, 3 + Math.log10(nodeSizeScore(node) + 1) * 1.5);
    ctx.fillStyle = color;
    ctx.beginPath();
    ctx.arc(node.x ?? 0, node.y ?? 0, r + 3, 0, 2 * Math.PI);
    ctx.fill();
  }, []);

  const tooltip = useCallback(
    (node: GraphNode): string => buildTooltip(node, focusDistance, fontSize),
    [focusDistance, fontSize],
  );

  const nodeThreeObject = useCallback((node: GraphNode) => {
    const m = nodeMesh(node, colorMode);
    meshIndex.set(node.id, m);
    const baseAlpha = ALPHA_BY_CONF[node.confidence ?? ''] ?? 1;
    const op = dimmedNodesRef.current.has(node.id) ? 0.2 * baseAlpha : baseAlpha;
    const hex = searchHighlightRef.current.has(node.id)
      ? SEARCH_HIGHLIGHT_HEX
      : nodeColorHex(node, colorMode);
    m.material = nodeMaterial(hex, op);
    return m;
  }, [colorMode, meshIndex]);

  return {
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
  };
}
