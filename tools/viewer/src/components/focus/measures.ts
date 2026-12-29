import type { Measure } from '@/lib/focusLabels';
import type { Measures } from '@/lib/focusLayout';

const FOCUS_FONT = '-apple-system, system-ui, sans-serif';

let context: CanvasRenderingContext2D | null = null;

function measureWith(weight: number, size: number): Measure {
  const cache = new Map<string, number>();
  return text => {
    const known = cache.get(text);
    if (known !== undefined) return known;
    context ??= document.createElement('canvas').getContext('2d');
    if (!context) return text.length * size;
    context.font = `${weight} ${size}px ${FOCUS_FONT}`;
    const { width } = context.measureText(text);
    cache.set(text, width);
    return width;
  };
}

// measures gives the width of a text as the browser draws it, so that names can
// be shortened to fit before they are drawn.
export const measures: Measures = {
  regular: size => measureWith(400, size),
  bold: size => measureWith(600, size),
};
