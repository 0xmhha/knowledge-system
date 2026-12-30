// The step of the text sizes that the user chose. The sizes themselves are
// variables in app/globals.css.

export const TEXT_SIZES = ['S', 'M', 'L'] as const;
export type TextSize = (typeof TEXT_SIZES)[number];

export const DEFAULT_TEXT_SIZE: TextSize = 'M';

export const TEXT_SIZE_KEY = 'ckg.fontSize';

// TEXT_SIZE_SCRIPT belongs in the head of every page. It sets the text size
// before the first paint, so the page never jumps.
export const TEXT_SIZE_SCRIPT = `(function () {
  var size;
  try { size = localStorage.getItem('${TEXT_SIZE_KEY}'); } catch (_) {}
  if (${JSON.stringify(TEXT_SIZES)}.indexOf(size) < 0) size = '${DEFAULT_TEXT_SIZE}';
  document.documentElement.dataset.textSize = size;
})()`;
