import type { NodeId } from '@/types';
import type { IAPI } from '@/lib/api';
import { missingNodes } from '@/lib/focusGraph';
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
    useStore.getState().addEdges(fresh, ids);
  } catch (e) {
    useStore.getState().setLoadError(
      `Could not load edges, so some connections are missing (${describeError(e)}).`);
  }
}

// inFlight lets a selection wait for the request that already runs for it.
const inFlight = new Map<NodeId, Promise<void>>();

// loadNeighborhood brings a node, all its edges and all its neighbors into the
// store. It rejects when a request fails.
export function loadNeighborhood(api: IAPI, id: NodeId): Promise<void> {
  const running = inFlight.get(id);
  if (running) return running;
  const load = fetchNeighborhood(api, id).finally(() => inFlight.delete(id));
  inFlight.set(id, load);
  return load;
}

async function fetchNeighborhood(api: IAPI, id: NodeId): Promise<void> {
  const { nodes, edgesLoaded, addEdges } = useStore.getState();
  await Promise.all([
    nodes.has(id) ? undefined : loadMissingNodes(api, [id]),
    edgesLoaded.has(id) ? undefined : api.edges([id]).then(edges => addEdges(edges, [id])),
  ]);
  await loadMissingNodes(api, missingNodes(id, useStore.getState()));
}

async function loadMissingNodes(api: IAPI, ids: NodeId[]): Promise<void> {
  if (ids.length === 0) return;
  const found = await api.nodesByIds(ids);
  const known = new Set(found.map(n => n.id));
  // An id the index has no node for is shown under its id, so that the number
  // of neighbors stays true.
  const unknown = ids.filter(id => !known.has(id)).map(id => ({ id }));
  useStore.getState().loadNodes([...found, ...unknown]);
}
