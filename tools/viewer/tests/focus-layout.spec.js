// The rules of the focus view that need no browser: which neighbors it shows,
// in which order, under which names and where.
import { test, expect } from '@playwright/test';
import { neighborhoodOf } from '../src/lib/focusGraph.ts';
import { clipMiddle, neighborLabels, wrapName } from '../src/lib/focusLabels.ts';
import { layoutFocus } from '../src/lib/focusLayout.ts';
import { focusStateOf, pick, startWalk, stepTo } from '../src/lib/walk.ts';

const measureAt = (size) => (text) => text.length * size * 0.6;
const measures = { regular: measureAt, bold: measureAt };
const AREA = { x: 0, y: 60, width: 730, height: 680 };
const MEDIUM = { name: 14, detail: 12, title: 15 };
const LARGE = { name: 16, detail: 14, title: 17 };

const callable = (id, extra = {}) => ({
  id, name: id, qualified_name: `example.com/pkg:${id}`, type: 'callable', in_degree: 0, out_degree: 0, ...extra,
});

// graph builds the store's index from nodes and [src, dst, type] triples.
function graph(nodes, triples, filters = {}) {
  const edges = triples.map(([src, dst, type = 'calls']) => ({ src, dst, type }));
  const group = (key) => {
    const map = new Map();
    for (const e of edges) map.set(e[key], [...(map.get(e[key]) ?? []), e]);
    return map;
  };
  return {
    nodes: new Map(nodes.map((n) => [n.id, n])),
    edgesBySrc: group('src'), edgesByDst: group('dst'),
    edgesLoaded: new Set(nodes.map((n) => n.id)),
    edgeTypeWhitelist: new Set(['calls', 'uses_type', 'invokes']),
    hiddenNodeKinds: new Set(), excludeTests: false, traceDirection: 'both',
    ...filters,
  };
}

const ids = (neighbors) => neighbors.map((n) => n.node.id);
const hood = (id, g, walked = {}) => neighborhoodOf(id, g, g, walked);

test('orders calls first, then this project, then the way on, then names', () => {
  const g = graph([
    callable('mid'),
    callable('b'), callable('a'),
    callable('far', { out_degree: 9 }), callable('busy', { in_degree: 99 }),
    callable('ext', { type: 'external', out_degree: 50 }),
    callable('used', { type: 'type', out_degree: 70 }),
  ], [['mid', 'b'], ['mid', 'a'], ['mid', 'far'], ['mid', 'busy'], ['mid', 'ext'], ['mid', 'used', 'uses_type']]);
  expect(ids(hood('mid', g).sides.out)).toEqual(['far', 'a', 'b', 'busy', 'ext', 'used']);

  const back = graph([
    callable('mid'), callable('leaf', { out_degree: 9 }), callable('called', { in_degree: 2 }),
  ], [['leaf', 'mid'], ['called', 'mid']]);
  expect(ids(hood('mid', back).sides.in)).toEqual(['called', 'leaf']);
});

test('everything that happens at run time comes before types', () => {
  const kinds = ['uses_type', 'implements', 'invokes', 'spawns', 'http_calls', 'calls', 'dispatches_to'];
  const g = graph(
    [callable('mid'), ...kinds.map((k) => callable(k, { out_degree: k === 'uses_type' ? 9 : 0 }))],
    [...kinds.map((k) => ['mid', k, k]), ['mid', 'calls', 'uses_type']],
    { edgeTypeWhitelist: new Set(kinds) },
  );
  const { out } = hood('mid', g).sides;
  expect(ids(out)).toEqual(
    ['calls', 'dispatches_to', 'http_calls', 'invokes', 'spawns', 'uses_type', 'implements']);
  expect(out[0].out).toEqual(['calls', 'uses_type']);
});

test('counts a neighbor once and keeps a symbol that uses itself out of the totals', () => {
  const g = graph([callable('mid'), callable('both')], [
    ['mid', 'both'], ['mid', 'both', 'uses_type'], ['both', 'mid'], ['mid', 'mid'],
  ]);
  const { sides, self } = hood('mid', g);
  expect([ids(sides.in), ids(sides.out)]).toEqual([[], ['both']]);
  expect(sides.out[0].out).toEqual(['calls', 'uses_type']);
  expect(sides.out[0].in).toEqual(['calls']);
  expect(self).toEqual(['calls']);
  // Reached from "both" by a step to the right, it stands on the left.
  expect(ids(hood('mid', g, { in: 'both' }).sides.in)).toEqual(['both']);
});

test('filters neighbors, not the selected node, and says what it hides', () => {
  const nodes = [callable('mid', { type: 'field' }), callable('a'), callable('t', { type: 'type' })];
  const g = graph(nodes, [['a', 'mid'], ['mid', 't', 'uses_type'], ['mid', 'a', 'contains']], {
    hiddenNodeKinds: new Set(['field', 'type']),
  });
  const { sides, hidden, hiddenBy } = hood('mid', g);
  expect([ids(sides.in), ids(sides.out)]).toEqual([['a'], []]);
  expect(hidden).toEqual({ in: 0, out: 1 });
  expect(hiddenBy).toEqual(['Type']);
});

test('tells the neighbors that edge kinds alone hide from the others', () => {
  const g = graph([
    callable('mid'), callable('a'), callable('b'),
    callable('f', { type: 'field' }), callable('s', { type: 'type' }), callable('t', { file_path: 'pkg/a_test.go' }),
  ], [
    ['a', 'mid', 'references'], ['mid', 'b', 'contains'],
    ['mid', 'f', 'reads_field'], ['mid', 's', 'uses_type'], ['t', 'mid', 'references'],
  ], { hiddenNodeKinds: new Set(['field', 'type']), excludeTests: true });
  const { sides, hidden, offKinds, hiddenBy } = hood('mid', g);
  expect([ids(sides.in), ids(sides.out)]).toEqual([[], []]);
  expect(hidden).toEqual({ in: 2, out: 3 });
  expect(offKinds).toEqual({ count: 2, types: ['contains', 'references'] });
  expect(hiddenBy).toEqual(['Field', 'Type', 'reads field', 'references', 'tests']);

  const edgeTypeWhitelist = new Set([...g.edgeTypeWhitelist, ...offKinds.types]);
  const after = hood('mid', { ...g, edgeTypeWhitelist });
  expect([ids(after.sides.in), ids(after.sides.out)]).toEqual([['a'], ['b']]);
  expect(after.offKinds).toEqual({ count: 0, types: [] });
});

test('gives no numbers while a neighbor or the edges are missing', () => {
  const g = graph([callable('mid')], [['mid', 'later']]);
  expect(hood('mid', g)).toBeNull();
  expect(hood('mid', { ...graph([callable('mid')], []), edgesLoaded: new Set() })).toBeNull();
});

test('a walk goes back the way it came, also from far down a list', () => {
  const callers = Array.from({ length: 40 }, (_, i) => callable(`c${String(i).padStart(2, '0')}`));
  const g = graph([callable('hub'), ...callers], callers.map((c) => [c.id, 'hub']));
  const walk = stepTo(startWalk('c33'), 'out', 'hub');
  const state = focusStateOf({ ...g, walk });
  expect(state.neighborhood.sides.in[state.candidates.in].node.id).toBe('c33');
  expect(state.cameFrom).toBe('c33');
  const picture = pictureOf(state, g);
  expect(picture.nodes.map((n) => n.node.id)).toContain('c33');
  expect(picture.sides.in).toMatchObject({
    total: 40, pages: { range: { text: '33–40 of 40' }, previous: { target: 24 }, next: { target: null } },
  });
  expect(stepTo(walk, 'in', 'c33').trail).toEqual(['c33', 'hub']);
  // Highlighting another caller changes where the walk goes next.
  const picked = focusStateOf({ ...g, walk: pick(walk, 'in', 'c02') });
  expect(picked.candidates.in).toBe(2);
});

test('walking back keeps the heading, a step to a new node sets it', () => {
  const g = graph(
    ['top', 'a', 'b', 'c'].map(callable), [['top', 'a'], ['a', 'b'], ['a', 'c']]);
  const sideOf = (walk) => focusStateOf({ ...g, walk }).side;
  const returned = stepTo(stepTo(startWalk('a'), 'out', 'b'), 'in', 'a');
  // Down now leads from b to c, not into the callers of a.
  expect(sideOf(returned)).toBe('out');
  expect(focusStateOf({ ...g, walk: returned }).candidates.out).toBe(0);
  expect(sideOf(stepTo(returned, 'in', 'top'))).toBe('out');
  const climbed = stepTo(startWalk('b'), 'in', 'a');
  expect(sideOf(climbed)).toBe('in');
  expect(sideOf(stepTo(climbed, 'out', 'c'))).toBe('in');
});

function pictureOf(state, g, { area = AREA, textSizes = MEDIUM } = {}) {
  return layoutFocus({
    center: g.nodes.get(state.centerId), sides: state.neighborhood.sides, self: state.neighborhood.self,
    candidates: state.candidates, cameFrom: state.cameFrom, area, textSizes, measures,
  });
}

for (const [width, height] of [[730, 680], [610, 550], [1300, 700]]) {
  test(`rows keep apart and inside ${width}x${height}`, () => {
    const names = Array.from({ length: 30 }, (_, i) =>
      callable(`AVeryLongNameThatNeedsShorteningBecauseItIsLong${i}`));
    const g = graph([callable('mid'), ...names], names.map((n, i) => (i % 2 ? [n.id, 'mid'] : ['mid', n.id])));
    const picture = pictureOf(focusStateOf({ ...g, walk: startWalk('mid') }), g, { area: { ...AREA, width, height } });
    const { center, nodes, fit } = picture;
    expect(fit.k).toBeLessThanOrEqual(1);
    const boxes = [center, ...nodes.map((n) => n.box)].map((b) => ({
      left: b.x * fit.k + fit.x, right: (b.x + b.width) * fit.k + fit.x,
      top: b.y * fit.k + fit.y, bottom: (b.y + b.height) * fit.k + fit.y,
    }));
    for (const [i, a] of boxes.entries()) {
      expect(a.left).toBeGreaterThanOrEqual(0);
      expect(a.right).toBeLessThanOrEqual(width);
      expect(a.top).toBeGreaterThanOrEqual(AREA.y);
      expect(a.bottom).toBeLessThanOrEqual(AREA.y + height);
      for (const b of boxes.slice(i + 1)) {
        expect(a.right <= b.left || b.right <= a.left || a.bottom <= b.top || b.bottom <= a.top).toBe(true);
      }
    }
    for (const side of ['in', 'out']) expect(nodes.filter((n) => n.side === side).length).toBeLessThanOrEqual(8);
    const labels = nodes.map((n) => `${n.label.name} ${n.label.detail}`);
    expect(new Set(labels).size).toBe(labels.length);
  });
}

for (const total of [9, 166, 1234]) {
  test(`the heading stays clear of the page buttons with ${total} neighbors`, () => {
    const callers = Array.from({ length: total }, (_, i) => callable(`c${i}`));
    const g = graph([callable('hub'), ...callers], callers.map((c) => [c.id, 'hub']));
    const state = focusStateOf({ ...g, walk: startWalk('hub') });
    for (const textSizes of [MEDIUM, LARGE]) {
      const picture = pictureOf(state, g, { area: { ...AREA, width: 612, height: 552 }, textSizes });
      const { sides: { in: { box, title, pages } } } = picture;
      const titleWidth = measures.bold(textSizes.title)(`${title.text} ↑↓`);
      const rangeWidth = measures.regular(textSizes.detail)(pages.range.text);
      expect(title.x - titleWidth).toBeGreaterThanOrEqual(box.x);
      expect(pages.previous.y).toBeGreaterThan(title.y);
      expect(pages.range.x - rangeWidth).toBeGreaterThan(pages.next.x + pages.next.width);
      expect(pages.next.y + pages.next.height).toBeLessThanOrEqual(picture.nodes[0].box.y);
    }
  });
}

test('keeps every text at its full size down to 540 px', () => {
  const callers = Array.from({ length: 1234 }, (_, i) => callable(`caller${i}`));
  const g = graph(
    [callable('aHubWithAVeryLongName'), ...callers],
    callers.map((c, i) => (i % 2 ? [c.id, 'aHubWithAVeryLongName'] : ['aHubWithAVeryLongName', c.id])));
  const state = focusStateOf({ ...g, walk: startWalk('aHubWithAVeryLongName') });
  for (const textSizes of [MEDIUM, LARGE]) {
    for (let width = 540; width <= 730; width += 30) {
      expect(pictureOf(state, g, { area: { ...AREA, width }, textSizes }).fit.k, `at ${width} px`).toBe(1);
    }
  }
});

test('the selected node says what it is and where it lives', () => {
  const g = graph([callable('main', { qualified_name: 'example.com/cmd/cks:main' })], []);
  const { place } = pictureOf(focusStateOf({ ...g, walk: startWalk('main') }), g).center;
  expect(place.text).toBe('Callable · cks');
});

test('names that look the same get a longer place', () => {
  const at = (path, file) => ({
    neighbor: {
      node: callable('Close', { qualified_name: `example.com/${path}:Close`, file_path: file, start_line: 7 }),
      in: ['calls'], out: [],
    },
    side: 'in', isCameFrom: false,
  });
  const details = neighborLabels(
    [at('a/store', 'a/store/x.go'), at('b/store', 'b/store/x.go'), at('b/store', 'b/store/y.go')],
    400, measureAt(14), measureAt(12),
  ).map((l) => l.detail);
  expect(details).toEqual(['calls · a/store', 'calls · x.go:7', 'calls · y.go:7']);
});

test('the line of the neighbor the user came from fits its row in whole words', () => {
  const neighbor = { node: callable('Close', { qualified_name: 'example.com/viewerapi:Close' }), in: ['calls'], out: [] };
  const detail = measureAt(LARGE.detail);
  const lineAt = (width) => {
    const [label] = neighborLabels([{ neighbor, side: 'in', isCameFrom: true }], width, measureAt(LARGE.name), detail);
    return label.mark + label.detail;
  };
  for (let width = 100; width <= 280; width += 10) expect(detail(lineAt(width)), `at ${width} px`).toBeLessThanOrEqual(width);
  expect([100, 180, 280].map(lineAt))
    .toEqual(['↩ came from', '↩ came from · calls', '↩ came from · calls · viewerapi']);
});

test('shortens names in the middle and wraps them at words', () => {
  const length = (text) => text.length;
  expect(clipMiddle('short', 10, length)).toBe('short');
  expect(clipMiddle('LoadRetainedInstances', 11, length)).toBe('LoadRe…nces');
  expect(wrapName('MaterializeReadTree', 11, 3, length)).toEqual(['Materialize', 'ReadTree']);
  expect(wrapName('x'.repeat(90), 10, 3, length)).toHaveLength(3);
  // Words a little longer than half a line leave the most room unused.
  expect(wrapName('Abcdef'.repeat(40), 10, 3, length).length).toBeLessThanOrEqual(3);
  expect(wrapName('anything', 0, 1, length).length).toBeGreaterThan(0);
});
