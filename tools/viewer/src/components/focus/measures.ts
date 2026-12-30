import type { Measure } from '@/lib/focusLabels';
import type { Measures } from '@/lib/focusLayout';

let context: CanvasRenderingContext2D | null = null;

function measureWith(font: string, weight: number, size: number): Measure {
  const cache = new Map<string, number>();
  return text => {
    const known = cache.get(text);
    if (known !== undefined) return known;
    context ??= document.createElement('canvas').getContext('2d');
    if (!context) return text.length * size;
    context.font = `${weight} ${size}px ${font}`;
    const { width } = context.measureText(text);
    cache.set(text, width);
    return width;
  };
}

// measuresIn gives the width of a text as the browser draws it in a font, so that
// names can be shortened to fit before they are drawn.
export const measuresIn = (font: string): Measures => ({
  regular: size => measureWith(font, 400, size),
  bold: size => measureWith(font, 600, size),
});
