import type { CommitGraph } from '@/types';
import type { IAPI } from '@/lib/api';
import { loadEdges } from '@/lib/loadEdges';
import { useStore } from '@/store/store';
import { isTestPath } from '@/lib/testFilter';

// Node limit is now driven by store.nodeLimit (user-controllable via
// the TopBar select). The store enforces a clamp of [100, 100000];
// recomputeVisible reads the live value at fetch time so a toggle
// applies on the very next refetch without prop-drilling.
//
// Earlier iteration (2026-05-22 morning) loaded 32K production nodes
// to honour the "load everything once" intent. Real-world test on the
// user's notebook (2026-05-22 afternoon) showed that scale exceeded
// available GPU/CPU — every interaction stalled. The default is 5K
// (notebook-friendly) but the user can dial up or down freely.

// recomputeVisible builds the next CommitGraph and returns it. It does NOT
// commit — callers run store.commit() so the renderer sees one push. Nodes and
// edges are fetched into the store on the way; that does not trigger a render.
export async function recomputeVisible(api: IAPI): Promise<CommitGraph> {
  const s = useStore.getState();
  s.setLoadError(null);

  // Boot seed = the top nodeLimit nodes by PageRank, without the kinds the
  // user has hidden. Hidden kinds would otherwise fill the limit with nodes
  // nobody sees; showing one of them again refetches the seed (App.tsx).
  const hidden = s.hiddenNodeKinds;
  let top = await api.topNodes('pagerank', s.nodeLimit, [...hidden]);

  // Apply test-code filter client-side. Keeping the filter on the
  // client means the toggle in TopBar reapplies without re-fetching;
  // the trade-off is wire-time bandwidth, accepted because the
  // payload still stays well under 32 MB on the target repo.
  if (s.excludeTests) {
    top = top.filter(n => !isTestPath(n.file_path));
  }

  // Nodes enter the graph after their edges and all edges arrive in one
  // store update: each change re-ingests the graph and restarts the layout.
  // If the edges fail to load, loadEdges reports it and the nodes are shown
  // without them.
  const ids = top.map(n => n.id);
  await loadEdges(api, ids);
  s.loadNodes(top);
  s.setSeedHiddenKinds(hidden);

  return { visibleIds: new Set(ids), reason: 'boot' };
}
