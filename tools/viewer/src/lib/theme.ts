// theme.ts owns the colors of the data: node and edge kinds, languages, and
// clusters. The colors of the interface are the variables in app/globals.css.

export type Theme = 'light' | 'dark';

// THEME_KEY stores what the user chose: "light", "dark", or anything else to
// follow the operating system.
export const THEME_KEY = 'ckg.theme';

// THEME_SCRIPT belongs in the head of every page. It sets the theme before the
// first paint, so the page never flashes in the other one.
export const THEME_SCRIPT = `(function () {
  var choice;
  try { choice = localStorage.getItem('${THEME_KEY}'); } catch (_) {}
  if (choice !== 'light' && choice !== 'dark') {
    choice = matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
  }
  document.documentElement.dataset.theme = choice;
})()`;

// ThemedColor is one color in both themes, as #rrggbb.
export type ThemedColor = Readonly<Record<Theme, string>>;

// domColor writes a color for CSS and SVG, where the browser picks the theme. A
// canvas has to pick it itself.
export function domColor({ light, dark }: ThemedColor): string {
  return `light-dark(${light}, ${dark})`;
}

// TRANSPARENT lets the background of the page show through a canvas.
export const TRANSPARENT = 'rgba(0,0,0,0)';

// RING_INNER sets the ring on the last selected node off from the nodes around
// it. It is white in both themes, because the nodes of the light one are dark.
export const RING_INNER = '#ffffff';

type Channels = readonly [red: number, green: number, blue: number];

function channels(color: string): Channels {
  const hex = parseInt(color.slice(1), 16);
  return [(hex >> 16) & 0xff, (hex >> 8) & 0xff, hex & 0xff];
}

const toHex = (values: ReadonlyArray<number>): string =>
  `#${values.map(v => Math.round(v).toString(16).padStart(2, '0')).join('')}`;

export function withAlpha(color: string, alpha: number): string {
  return toHex([...channels(color), alpha * 255]);
}

// mix goes from one color to another as share goes from 0 to 1.
export function mix(from: string, to: string, share: number): string {
  const end = channels(to);
  return toHex(channels(from).map((v, i) => v + (end[i] - v) * share));
}

type Hsl = readonly [hue: number, saturation: number, lightness: number];

function toHsl(color: string): Hsl {
  const [r, g, b] = channels(color).map(v => v / 255);
  const max = Math.max(r, g, b);
  const range = max - Math.min(r, g, b);
  const lightness = max - range / 2;
  if (range === 0) return [0, 0, lightness];
  const sector = max === r ? ((g - b) / range + 6) % 6 : max === g ? (b - r) / range + 2 : (r - g) / range + 4;
  return [sector * 60, range / (1 - Math.abs(2 * lightness - 1)), lightness];
}

function fromHsl([hue, saturation, lightness]: Hsl): string {
  const reach = saturation * Math.min(lightness, 1 - lightness);
  return toHex([0, 8, 4].map(offset => {
    const k = (offset + hue / 30) % 12;
    return 255 * (lightness - reach * Math.max(-1, Math.min(k - 3, 9 - k, 1)));
  }));
}

function luminance(color: string): number {
  const [r, g, b] = channels(color).map(v => {
    const share = v / 255;
    return share <= 0.04045 ? share / 12.92 : ((share + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function contrast(a: string, b: string): number {
  const [low, high] = [luminance(a), luminance(b)].sort((x, y) => x - y);
  return (high + 0.05) / (low + 0.05);
}

// The value of --bg in globals.css, which all graphs are drawn on.
const BACKGROUND: ThemedColor = { light: '#f6f7f9', dark: '#15171c' };
// What a shape needs to be told from its background (WCAG 2.2, 1.4.11).
const MIN_SHAPE_CONTRAST = 3;
const LIGHTNESS_STEP = { light: -0.01, dark: 0.01 } as const;

// themed makes a color visible in both themes. It keeps the hue and moves only
// the lightness, and that no further than necessary.
function themed(color: string): ThemedColor {
  const fit = (theme: Theme): string => {
    const [hue, saturation, start] = toHsl(color);
    let fitted = color;
    for (let l = start; contrast(fitted, BACKGROUND[theme]) < MIN_SHAPE_CONTRAST; l += LIGHTNESS_STEP[theme]) {
      fitted = fromHsl([hue, saturation, l]);
    }
    return fitted;
  };
  return { light: fit('light'), dark: fit('dark') };
}

// The colors of both themes stay apart for red-green color-blind readers.
export const NODE_COLORS = {
  callable:  { dark: '#197ef7', light: '#031396' },
  type:      { dark: '#fcae25', light: '#d47717' },
  interface: { dark: '#01b58e', light: '#459974' },
  field:     { dark: '#ec97fa', light: '#df20fb' },
  constant:  { dark: '#c0fc57', light: '#063f08' },
  variable:  { dark: '#a57906', light: '#7f5d08' },
  module:    { dark: '#99f7ff', light: '#04668d' },
  external:  { dark: '#c245b2', light: '#7a09cf' },
} as const satisfies Record<string, ThemedColor>;

// UNKNOWN_COLOR is for data without a kind, language, or cluster of its own.
export const UNKNOWN_COLOR = themed('#b0b3c6');

// The strongest line of each theme.
const INK: ThemedColor = { dark: '#ffffff', light: '#1f2328' };

const LANGUAGE_COLORS: Readonly<Record<string, ThemedColor>> = {
  go: themed('#29c7e8'), ts: themed('#5c9eff'), sol: themed('#ffc46b'),
};

export function languageColor(language: string | undefined): ThemedColor {
  return LANGUAGE_COLORS[language ?? ''] ?? UNKNOWN_COLOR;
}

export const EDGE_COLORS = {
  // Structural: muted, except imports and exports.
  contains:             themed('#6b7a90'),
  defines:              themed('#7f8fa6'),
  imports:              themed('#64b5f6'),
  exports:              themed('#ffb74d'),
  tests:                themed('#8bc34a'),

  // Type relations: blue family for inheritance.
  uses_type:            themed('#b39ddb'),
  instantiates:         themed('#81c784'),
  references:           themed('#bcc6d4'),
  implements:           themed('#66ccff'),
  extends:              themed('#6699ff'),
  overrides:            themed('#3377cc'),
  using_for:            themed('#ddaa66'),
  // Data access: green reads, red writes.
  reads_field:          themed('#99ff99'),
  writes_field:         themed('#ff9999'),
  reads_mapping:        themed('#66cc99'),
  writes_mapping:       themed('#cc6666'),
  emits_event:          themed('#ff7733'),
  // Attached metadata.
  has_modifier:         themed('#66e0e0'),
  has_decorator:        themed('#cc99ff'),
  operates_on:          themed('#9fa8da'),
  governed_by:          themed('#ffd180'),
  has_security_pattern: themed('#ff8a80'),

  // Execution: calls stay the strongest edge on the canvas.
  calls:                INK,
  invokes:              themed('#ffaa00'),
  dispatches_to:        themed('#ffd54f'),
  registers:            themed('#dce775'),
  handles:              themed('#ffb380'),
  runs_func:            themed('#ffe0b2'),
  literal_passed_to:    themed('#c5cae9'),
  propagates_error:     themed('#ff6e6e'),
  reverts_with:         themed('#ff4081'),
  timeout_path:         themed('#ffcc44'),
  cancellation_path:    themed('#ff5544'),
  awaits:               themed('#99ccff'),

  // Concurrency: magenta for channels and goroutines, red/green for locks.
  spawns:               themed('#ff66cc'),
  sends_to:             themed('#ff99cc'),
  recvs_from:           themed('#cc66cc'),
  closes:               themed('#b388ff'),
  triggers:             themed('#f48fb1'),
  flows_to:             themed('#ce93d8'),
  acquires_lock:        themed('#ff5577'),
  releases_lock:        themed('#55cc77'),
  accessed_under_lock:  themed('#ffcc66'),
  runs_under_lock:      themed('#ffb74d'),

  // Distributed.
  listens_on:           themed('#44aaff'),
  handles_message:      themed('#44ccaa'),
  rpc_calls:            themed('#ff9944'),
  http_calls:           themed('#ffaa44'),
  grpc_listens_on:      themed('#9966ff'),
  grpc_calls:           themed('#cc88ff'),
  serves:               themed('#4dd0e1'),
  requests:             themed('#ffcc80'),
  links_to:             themed('#80cbc4'),
  binds_to:             themed('#ffd700'),

  // Git history.
  changed_in:           themed('#888899'),
  blame:                themed('#aa9988'),
  has_hunk:             themed('#9988aa'),
  adjacent:             themed('#776688'),
  modifies:             themed('#c4945c'),

  other:                themed('#999999'),
} as const satisfies Record<string, ThemedColor>;

export const GROUP_COLORS = {
  structural: themed('#888888'),
  semantic: themed('#6699ff'),
  execution: INK,
  concurrency: themed('#ff66cc'),
  distributed: themed('#44aaff'),
  temporal: themed('#888899'),
  other: themed('#999999'),
} as const satisfies Record<string, ThemedColor>;

// The colors below are asked for once per point and frame.
function cached<Key>(make: (key: Key) => ThemedColor): (key: Key) => ThemedColor {
  const known = new Map<Key, ThemedColor>();
  return key => {
    let color = known.get(key);
    if (!color) {
      color = make(key);
      known.set(key, color);
    }
    return color;
  };
}

const hueColor = (hue: number): ThemedColor => themed(fromHsl([hue, 0.72, 0.66]));

// Turning by the golden angle gives clusters with neighboring numbers clearly
// different hues. A cluster has the same color in every session.
const GOLDEN_ANGLE = 137.508;
const numberedColor = cached((id: number) => hueColor((id * GOLDEN_ANGLE) % 360));

export function clusterColor(id: number | null | undefined): ThemedColor {
  return id != null && id >= 0 ? numberedColor(id) : UNKNOWN_COLOR;
}

const CATEGORY_COLORS: Readonly<Record<string, ThemedColor>> = {
  consensus: themed('#7b2ff2'), state: themed('#1a73e8'), crypto: themed('#e37400'), p2p: themed('#188038'),
  txpool: themed('#d01884'), vm: themed('#9334e6'), rpc: themed('#e8710a'),
  go: themed('#00758d'), solidity: themed('#b06000'), sol: themed('#b06000'), markdown: themed('#5f6368'),
  production: themed('#1a73e8'), test: themed('#d93025'),
  '': UNKNOWN_COLOR,
};

// categoryColor gives a value of a chunk (its category, language, or kind) a
// color. A value the table does not know gets a hue made from its letters.
export const categoryColor = cached((value: string): ThemedColor => {
  if (Object.hasOwn(CATEGORY_COLORS, value)) return CATEGORY_COLORS[value];
  let hash = 0;
  for (const letter of value) hash = (hash * 31 + letter.charCodeAt(0)) >>> 0;
  return hueColor(hash % 360);
});
