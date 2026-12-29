import { useEffect, useRef } from 'react';
import type { Side } from '@/lib/focusGraph';
import { focusStateOf, type FocusState, type Walk } from '@/lib/walk';
import { useStore } from '@/store/store';

type Move = { step: Side } | { highlight: 1 | -1 };

const MOVES: Readonly<Record<string, Move>> = {
  ArrowLeft: { step: 'in' },
  ArrowRight: { step: 'out' },
  ArrowUp: { highlight: -1 },
  ArrowDown: { highlight: 1 },
};

// Elements that use the arrow keys themselves. A checkbox does not, and it keeps
// the keyboard focus after the user has clicked a filter.
const OWN_ARROW_KEYS =
  'input:not([type="checkbox"]), textarea, select, [contenteditable="true"], [role="listbox"], .node-list, .call-flow';
const OPEN_DIALOG = 'dialog[open], [role="dialog"]';

function moveFor(ev: KeyboardEvent): Move | null {
  if (ev.altKey || ev.ctrlKey || ev.metaKey || ev.shiftKey) return null;
  if (ev.target instanceof Element && ev.target.closest(OWN_ARROW_KEYS)) return null;
  if (document.querySelector(OPEN_DIALOG)) return null;
  return MOVES[ev.key] ?? null;
}

function apply(move: Move, focus: FocusState): void {
  const { sides } = focus.neighborhood!;
  const { walkTo, highlightNeighbor } = useStore.getState();
  if ('step' in move) {
    const target = sides[move.step][focus.candidates[move.step]];
    if (target) walkTo(move.step, target.node.id);
    return;
  }
  const target = sides[focus.side][focus.candidates[focus.side] + move.highlight];
  if (target) highlightNeighbor(focus.side, target.node.id);
}

// useWalkKeys moves the focus view with the arrow keys. A key pressed while
// neighbors are loading waits for them, so quick presses end where slow ones
// do. Any other selection drops the waiting keys, and so does a failed load: the
// user reads the message and would not expect an old key to act afterwards.
// focus is the state on screen; each change of it is a chance to go on.
export function useWalkKeys(focus: FocusState | null, hasFailed: boolean): void {
  const waitingRef = useRef<{ walk: Walk | null; moves: Move[] }>({ walk: null, moves: [] });
  const hasFailedRef = useRef(hasFailed);
  hasFailedRef.current = hasFailed;

  const proceedRef = useRef(() => {
    const waiting = waitingRef.current;
    while (waiting.moves.length > 0) {
      const state = useStore.getState();
      const current = state.walk === waiting.walk ? focusStateOf(state) : null;
      const isStuck = !current?.neighborhood && hasFailedRef.current;
      if (!current || isStuck) { waiting.moves = []; return; }
      if (!current.neighborhood) return;
      apply(waiting.moves.shift()!, current);
      waiting.walk = useStore.getState().walk;
    }
  });
  useEffect(() => proceedRef.current(), [focus, hasFailed]);

  useEffect(() => {
    const onKeyDown = (ev: KeyboardEvent) => {
      const move = moveFor(ev);
      const { walk } = useStore.getState();
      if (!move || !walk) return;
      ev.preventDefault();
      const waiting = waitingRef.current;
      if (waiting.walk !== walk) waitingRef.current = { walk, moves: [] };
      // A held key repeats faster than answers arrive; it must not run on after
      // the user lets go.
      if (ev.repeat && waitingRef.current.moves.length > 0) return;
      waitingRef.current.moves.push(move);
      proceedRef.current();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);
}
