import type { NodeId } from '@/types';
import type { IAPI } from '@/lib/api';
import { useStore } from '@/store/store';

// describeError turns a caught value into text for the load-error banner.
export function describeError(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// loadEdges fetches the edges around ids into the store. It never throws: the
// nodes stay useful without edges, so a failure is shown in the load-error
// banner and the caller carries on.
export async function loadEdges(api: IAPI, ids: NodeId[]): Promise<void> {
  if (ids.length === 0) return;
  try {
    const fresh = await api.edges(ids);
    useStore.getState().addEdges(fresh);
  } catch (e) {
    useStore.getState().setLoadError(
      `Could not load edges, so some connections are missing (${describeError(e)}).`);
  }
}
