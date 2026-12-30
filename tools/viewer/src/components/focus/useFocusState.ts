import { useEffect, useMemo, useState } from 'react';
import { useShallow } from 'zustand/react/shallow';
import type { IAPI } from '@/lib/api';
import { SIDES } from '@/lib/focusGraph';
import { describeError, loadNeighborhood } from '@/lib/loadEdges';
import { focusStateOf, type FocusState } from '@/lib/walk';
import { useStore } from '@/store/store';

// Moving the highlight quickly down a long list should not load every row.
const PRELOAD_DELAY_MS = 120;

export interface LoadedFocus {
  focus: FocusState | null;
  // error is set when the neighbors could not be loaded.
  error: string | null;
  retry: () => void;
}

// useFocusState reads the focus view's content from the store and loads what is
// missing. An answer only fills the store, so a slow one cannot replace a later
// selection.
export function useFocusState(api: IAPI): LoadedFocus {
  const inputs = useStore(useShallow(s => ({
    walk: s.walk,
    nodes: s.nodes,
    edgesBySrc: s.edgesBySrc,
    edgesByDst: s.edgesByDst,
    edgesLoaded: s.edgesLoaded,
    edgeTypeWhitelist: s.edgeTypeWhitelist,
    hiddenNodeKinds: s.hiddenNodeKinds,
    excludeTests: s.excludeTests,
    traceDirection: s.traceDirection,
  })));
  const focus = useMemo(() => focusStateOf(inputs), [inputs]);
  const centerId = focus?.centerId ?? null;
  const isLoaded = focus?.neighborhood != null;

  const [failure, setFailure] = useState<{ id: string; message: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (!centerId || isLoaded) return;
    setFailure(null);
    loadNeighborhood(api, centerId).catch(e => setFailure({ id: centerId, message: describeError(e) }));
  }, [api, centerId, isLoaded, attempt]);

  // The highlighted neighbors are where the user is likely to go next. If one
  // of them fails to load, the error shows when the user gets there.
  const { neighborhood, candidates } = focus ?? {};
  const next = SIDES.map(side => neighborhood?.sides[side][candidates?.[side] ?? -1]?.node.id ?? '');
  const nextKey = next.join('\n');
  useEffect(() => {
    const ids = nextKey.split('\n').filter(Boolean);
    const timer = setTimeout(() => {
      for (const id of ids) loadNeighborhood(api, id).catch(() => {});
    }, PRELOAD_DELAY_MS);
    return () => clearTimeout(timer);
  }, [api, nextKey]);

  return {
    focus,
    // Another request may have loaded the node since its own one failed.
    error: !isLoaded && failure && failure.id === centerId ? failure.message : null,
    // Without the first call the old error shows until the effect runs.
    retry: () => { setFailure(null); setAttempt(n => n + 1); },
  };
}
