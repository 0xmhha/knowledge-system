// Measures the contrast of the text a person sees on the page (WCAG 2.2, 1.4.3).
import { expect } from '@playwright/test';

const MIN_CONTRAST = 4.5;

function luminance(rgb) {
  const [r, g, b] = rgb.map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4));
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast([a, b]) {
  const [low, high] = [luminance(a), luminance(b)].sort((x, y) => x - y);
  return (high + 0.05) / (low + 0.05);
}

// expectReadable takes texts with the pairs of colors, text and background, that
// each of them may have on screen. The texts in seen have to be among them, so
// that a check of nothing does not pass.
function expectReadable(texts, seen) {
  const all = texts.map((t) => t.text).join('\n');
  expect(seen.filter((text) => !all.includes(text)), 'texts that were not checked').toEqual([]);
  const faint = texts.map(({ pairs, ...text }) => {
    const [worst] = pairs.sort((a, b) => contrast(a) - contrast(b));
    const [color, background] = worst.map((rgb) => `rgb(${rgb.map(Math.round).join(', ')})`);
    return { ...text, color, background, contrast: Math.floor(contrast(worst) * 100) / 100 };
  }).filter((t) => t.contrast < MIN_CONTRAST);
  expect(faint).toEqual([]);
}

// measureTexts runs in the page. It returns every visible text that is more than
// an emoji, in its color and with what is painted behind it.
function measureTexts() {
  const SHAPES = 'rect, path, circle, ellipse, polygon';
  const HAS_LETTERS = /[^\s\p{Emoji_Presentation}\uFE0F]/u;

  // rgb(…) counts to 255 and color(srgb …) to 1.
  const parse = (color) => {
    const [r, g, b, a = 1] = color.match(/-?[\d.]+(e-?\d+)?/g).map(Number);
    const scale = color.startsWith('color(') ? 255 : 1;
    return [r * scale, g * scale, b * scale, a];
  };
  const over = ([r, g, b, a], below) => [r, g, b].map((v, i) => v * a + below[i] * (1 - a));
  const opacity = (el) => (el ? Number(getComputedStyle(el).opacity) * opacity(el.parentElement) : 1);
  const isShown = (el) => el.checkVisibility({ visibilityProperty: true, opacityProperty: true });

  // layers returns what an element paints, from back to front. Each layer is a
  // list, because a gradient has several colors.
  const layers = (el) => {
    const style = getComputedStyle(el);
    if (el.matches(SHAPES)) {
      if (style.fill === 'none') return [];
      const [r, g, b, a] = parse(style.fill);
      return [[[r, g, b, a * Number(style.fillOpacity)]]];
    }
    const stops = style.backgroundImage.match(/(rgba?|color)\([^)]*\)/g) ?? [];
    return [[parse(style.backgroundColor)], stops.map(parse)].filter((l) => l.length > 0);
  };

  // paintedBelow returns the colors that may be behind the element at a point,
  // or null when a person does not see the element there.
  const paintedBelow = (el, x, y) => {
    const stack = document.elementsFromPoint(x, y);
    const at = stack.indexOf(el);
    if (at < 0) return null;
    const isCover = (e) => !el.contains(e) && opacity(e) === 1 && layers(e).some((l) => l.every((c) => c[3] === 1));
    if (stack.slice(0, at).some(isCover)) return null;
    return stack.slice(at).reverse().reduce((behind, e) => {
      const strength = opacity(e);
      return layers(e).reduce((colors, layer) => colors.flatMap(
        (c) => layer.map(([r, g, b, a]) => over([r, g, b, a * strength], c))), behind);
    }, [[255, 255, 255]]);
  };

  const measure = (el, text, color, box) => {
    if (box.width === 0 || box.height === 0 || !isShown(el)) return null;
    const y = box.top + box.height / 2;
    // The middle of a long text may be cut off.
    for (const x of [box.left + box.width / 2, box.left + 3, box.right - 3]) {
      const behind = paintedBelow(el, x, y);
      if (!behind) continue;
      const [r, g, b, a] = parse(color);
      const front = [r, g, b, a * opacity(el)];
      return {
        text: text.trim().replace(/\s+/g, ' ').slice(0, 60),
        element: `${el.localName}.${el.getAttribute('class') ?? ''}`,
        pairs: behind.map((c) => [over(front, c), c]),
      };
    }
    return null;
  };

  // The names of a list or a picture may be outside of their scrolling frame.
  const boxOf = (node, el) => {
    el.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    if (el.namespaceURI.endsWith('svg')) return el.getBoundingClientRect();
    const range = document.createRange();
    range.selectNodeContents(node);
    return [...range.getClientRects()].find((r) => r.width > 0) ?? el.getBoundingClientRect();
  };

  // Texts that ignore the pointer are not found at their place otherwise.
  const reachable = document.createElement('style');
  reachable.textContent = '* { pointer-events: auto !important; }';
  document.head.append(reachable);
  const results = [];
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  while (walker.nextNode()) {
    const node = walker.currentNode;
    const el = node.parentElement;
    // WCAG makes an exception for controls that cannot be used now.
    if (!HAS_LETTERS.test(node.data) || el.closest('script, style, option, title, :disabled')) continue;
    const style = getComputedStyle(el);
    const color = el.namespaceURI.endsWith('svg') ? style.fill : style.color;
    results.push(measure(el, node.data, color, boxOf(node, el)));
  }
  for (const field of document.querySelectorAll('input:not([type]), input[type="text"], input[type="search"], select')) {
    const text = field.value || field.placeholder || '';
    const color = getComputedStyle(field, field.value ? null : '::placeholder').color;
    if (text) results.push(measure(field, text, color, boxOf(field, field)));
  }
  reachable.remove();
  return results.filter(Boolean);
}

// expectContrast checks all text on the page, the texts in seen among it.
export async function expectContrast(page, seen) {
  await page.evaluate(() => Promise.all(document.getAnimations()
    .filter((a) => a.effect.getComputedTiming().endTime !== Infinity).map((a) => a.finished)));
  expectReadable(await page.evaluate(measureTexts), seen);
}

// recordCanvasTexts runs in the page before its own code. It keeps what the last
// frame wrote on a canvas, with the color that most of the place had before.
export function recordCanvasTexts() {
  window.canvasTexts = [];
  const proto = CanvasRenderingContext2D.prototype;
  const { clearRect, fillText } = proto;
  const mostFrequent = ({ data }) => {
    const counts = new Map();
    for (let i = 0; i < data.length; i += 4) {
      const pixel = data.slice(i, i + 4).join();
      counts.set(pixel, (counts.get(pixel) ?? 0) + 1);
    }
    return [...counts].sort((a, b) => b[1] - a[1])[0][0].split(',').map(Number);
  };
  proto.clearRect = function (...args) {
    window.canvasTexts = [];
    return clearRect.apply(this, args);
  };
  proto.fillText = function (text, x, y, ...rest) {
    const width = this.measureText(text).width;
    const left = { center: x - width / 2, right: x - width }[this.textAlign] ?? x;
    const { a: scale, e, f } = this.getTransform();
    const [atX, atY] = [left * scale + e, (y - 6) * scale + f];
    const [wide, high] = [Math.max(1, width * scale), 8 * scale];
    // The space view may move a hit out of the picture.
    const isInside = atX >= 0 && atX + wide <= this.canvas.width && atY >= 0 && atY + high <= this.canvas.height;
    if (isInside) {
      const behind = this.getImageData(atX, atY, wide, high);
      window.canvasTexts.push({ text, color: this.fillStyle, behind: mostFrequent(behind) });
    }
    return fillText.call(this, text, x, y, ...rest);
  };
}

// expectCanvasContrast checks the texts on the canvas, the ones in seen among
// them. The page has to run recordCanvasTexts.
export async function expectCanvasContrast(page, seen) {
  const { texts, background } = await page.evaluate(() => ({
    texts: window.canvasTexts,
    background: getComputedStyle(document.body).backgroundColor.match(/\d+/g).map(Number),
  }));
  expectReadable(texts.map(({ text, color, behind }) => {
    const front = [1, 3, 5].map((at) => parseInt(color.slice(at, at + 2), 16));
    // The page shows through where the canvas is empty.
    const below = background.map((v, i) => v + (behind[i] - v) * behind[3] / 255);
    return { text, element: 'canvas', pairs: [[front, below]] };
  }), seen);
}
