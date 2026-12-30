// Canvas text is not in the DOM, so these helpers record where each frame draws it.

// recordTextBoxes runs in the page before its own code.
export function recordTextBoxes() {
  window.canvasTexts = [];
  const proto = CanvasRenderingContext2D.prototype;
  const { clearRect, fillText } = proto;
  proto.clearRect = function (...args) {
    window.canvasTexts = [];
    return clearRect.apply(this, args);
  };
  proto.fillText = function (text, x, y, ...rest) {
    const { width, actualBoundingBoxAscent: up, actualBoundingBoxDescent: down } = this.measureText(text);
    const left = { center: x - width / 2, right: x - width }[this.textAlign] ?? x;
    const size = parseFloat(this.font.match(/([\d.]+)px/)[1]);
    window.canvasTexts.push({ text, size, left, right: left + width, top: y - up, bottom: y + down });
    return fillText.call(this, text, x, y, ...rest);
  };
}

export const canvasTexts = (page) => page.evaluate(() => window.canvasTexts);

// overlapsIn lists the pairs of texts that cover each other.
export function overlapsIn(texts) {
  const isOver = (a, b) => a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom;
  return texts.flatMap((a, i) => texts.slice(i + 1).filter((b) => isOver(a, b)).map((b) => `"${a.text}" and "${b.text}"`));
}
