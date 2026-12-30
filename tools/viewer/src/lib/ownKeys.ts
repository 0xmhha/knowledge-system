// Who gets a key press: the browser, the element that has the keyboard focus, or
// the page with its shortcuts.

const isArrow = (key: string): boolean => key.startsWith('Arrow');
const isCharacter = (key: string): boolean => key.length === 1;

// The keys that elements need themselves. The first selector that fits decides.
const OWN_KEYS: ReadonlyArray<[selector: string, needs: (key: string) => boolean]> = [
  // A checkbox keeps the focus after a click on a filter.
  ['input[type="checkbox"]', key => key === ' '],
  // Characters jump to the option that starts with them.
  ['input[type="radio"], select, [role="listbox"]',
    key => isArrow(key) || isCharacter(key) || key === 'Home'],
  ['input, textarea', () => true],
  // Lists scroll with the arrow keys.
  ['.node-list, .call-flow', isArrow],
];

// isKeyTaken tells whether no shortcut of the page may act on a key press. A
// combination like Ctrl+V or Cmd+0 belongs to the browser. Shift does not make
// one: many layouts need it for "?" and "+". Any other key belongs to the element
// it was pressed in if that needs it. The event tells which one that is, and the
// focus does not: a handler that ran before may have moved it.
export function isKeyTaken(ev: KeyboardEvent): boolean {
  const { target, key } = ev;
  if (ev.altKey || ev.ctrlKey || ev.metaKey) return true;
  if (!(target instanceof Element)) return false;
  if (target instanceof HTMLElement && target.isContentEditable) return true;
  const owner = OWN_KEYS.find(([selector]) => target.closest(selector));
  return owner?.[1](key) ?? false;
}
