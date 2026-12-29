import { nodeKindSpec, SHAPE_PATHS } from '@/lib/nodeKinds';
import { domColor } from '@/lib/theme';

// ShapeIcon draws a node kind the way the 2D canvas does: same outline, same
// colour.
export default function ShapeIcon({ kind }: { kind: string | undefined }) {
  const { shape, color } = nodeKindSpec(kind);
  return (
    <svg width={18} height={14} viewBox="-1.8 -1.4 3.6 2.8" aria-hidden="true">
      <path d={SHAPE_PATHS[shape]} fill={domColor(color)} fillRule="evenodd" />
    </svg>
  );
}
