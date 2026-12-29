import { nodeKindSpec, SHAPE_PATHS, type NodeShape } from '@/lib/nodeKinds';

export function hexWithAlpha(hex: number, alpha: number): string {
  return `rgba(${(hex >> 16) & 0xff},${(hex >> 8) & 0xff},${hex & 0xff},${alpha})`;
}

// Path2D exists only in the browser, so the paths are built on first use.
const pathCache = new Map<NodeShape, Path2D>();
function shapePath(shape: NodeShape): Path2D {
  let p = pathCache.get(shape);
  if (!p) {
    p = new Path2D(SHAPE_PATHS[shape]);
    pathCache.set(shape, p);
  }
  return p;
}

// drawShape fills the outline of a node kind at (cx, cy), sized off `r`. The
// caller has already set ctx.fillStyle / ctx.globalAlpha.
export function drawShape(
  ctx: CanvasRenderingContext2D,
  kind: string | undefined,
  cx: number, cy: number, r: number,
): void {
  ctx.save();
  ctx.translate(cx, cy);
  ctx.scale(r, r);
  ctx.fill(shapePath(nodeKindSpec(kind).shape), 'evenodd');
  ctx.restore();
}
