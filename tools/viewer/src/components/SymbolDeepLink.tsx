'use client';

import { useEffect, useRef, useState } from 'react';
import { useSearchParams } from 'next/navigation';
import type { IAPI } from '@/lib/api';
import { describeError } from '@/lib/loadEdges';
import { SYMBOL_PARAM } from '@/lib/symbolLink';
import { useStore } from '@/store/store';
import type { NodeId } from '@/types';

interface Props {
  api: IAPI;
  onPick: (id: NodeId) => void;
}

// The symbol that this page load has already opened or reported as missing.
let settledSymbol: string | null = null;

// SymbolDeepLink picks the symbol that the address names (/?symbol=<id>). It
// does so once per page load: the Graph tab can lead to the same address again,
// and must then show what the user left there. It shows a banner when the symbol
// cannot be opened.
export default function SymbolDeepLink({ api, onPick }: Props) {
  const symbolId = useSearchParams().get(SYMBOL_PARAM);
  const [problem, setProblem] = useState<string | null>(null);
  // Read through a ref: a new callback must not pick the symbol again.
  const onPickRef = useRef(onPick);
  onPickRef.current = onPick;

  useEffect(() => {
    setProblem(null);
    if (!symbolId || symbolId === settledSymbol) return;
    const selectedOnArrival = useStore.getState().selectedId;
    let cancelled = false;
    (async () => {
      const failure = await loadSymbol(api, symbolId);
      if (cancelled) return;
      settledSymbol = symbolId;
      setProblem(failure);
      const { selectedId, clearSelection } = useStore.getState();
      // The user may have picked another node while this one was loading.
      if (selectedId !== selectedOnArrival) return;
      if (!failure) {
        onPickRef.current(symbolId);
        return;
      }
      // An earlier selection next to the message would look like the symbol.
      clearSelection();
    })();
    return () => { cancelled = true; };
  }, [api, symbolId]);

  if (!problem) return null;
  return (
    <div className="load-error-banner" role="alert">
      <span>⚠️ {problem}</span>
      <button type="button" onClick={() => setProblem(null)} aria-label="Dismiss message">✕</button>
    </div>
  );
}

// loadSymbol brings a symbol into the store and returns null, or returns why it
// cannot. It always asks the server: the store also holds ids that only appear
// in edges.
async function loadSymbol(api: IAPI, id: NodeId): Promise<string | null> {
  try {
    const nodes = await api.nodesByIds([id]);
    if (nodes.length === 0) {
      return `Symbol "${id}" is not in this index. It may have been renamed or removed.`;
    }
    useStore.getState().loadNodes(nodes);
    return null;
  } catch (e) {
    return `Could not load symbol "${id}" (${describeError(e)}).`;
  }
}
