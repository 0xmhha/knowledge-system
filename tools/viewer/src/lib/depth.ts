import type { CommitGraph, NodeId } from '@/types';
import type { IAPI } from '@/lib/api';
import { loadEdges } from '@/lib/loadEdges';
import { useStore, computeFocusDistance } from '@/store/store';
import { isTestPath } from '@/lib/testFilter';

const MAX_VISIBLE = 800;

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
// commit — callers run store.commit() so the renderer sees one push.
//
// Side effects allowed: nodes / edges may be lazy-fetched into the store
// during traversal (loadNodes / addEdges), but those mutate cache only and
// do not trigger render (canvas listens to visibleIds/focusDistance only).
export async function recomputeVisible(api: IAPI): Promise<CommitGraph> {
  const s = useStore.getState();
  const { anchorId, depth } = s;
  s.setLoadError(null);

  if (!anchorId) {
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

    return {
      visibleIds: new Set(ids),
      focusDistance: new Map(),
      reason: 'boot',
    };
  }

  const visible = new Set<NodeId>([anchorId]);
  let frontier: NodeId[] = [anchorId];
  const needFetch = new Set<NodeId>();
  if ((s.edgesBySrc.get(anchorId)?.length ?? 0) === 0 &&
      (s.edgesByDst.get(anchorId)?.length ?? 0) === 0) {
    needFetch.add(anchorId);
  }

  for (let d = 0; d < depth && visible.size < MAX_VISIBLE; d++) {
    if (needFetch.size) {
      const ids = [...needFetch];
      needFetch.clear();
      await loadEdges(api, ids);
    }

    const cur = useStore.getState();
    const next: NodeId[] = [];
    for (const id of frontier) {
      const outs = cur.edgesBySrc.get(id) ?? [];
      const ins = cur.edgesByDst.get(id) ?? [];
      for (const e of outs.concat(ins)) {
        const other = e.src === id ? e.dst : e.src;
        if (visible.has(other)) continue;
        visible.add(other);
        next.push(other);
        if (!cur.edgesBySrc.has(other) && !cur.edgesByDst.has(other)) {
          needFetch.add(other);
        }
        if (visible.size >= MAX_VISIBLE) break;
      }
      if (visible.size >= MAX_VISIBLE) break;
    }
    frontier = next;
    if (!frontier.length) break;
  }

  const cur = useStore.getState();
  const missing = [...visible].filter(id => !cur.nodes.has(id));
  if (missing.length) {
    const fetched = await api.nodesByIds(missing);
    if (fetched.length) cur.loadNodes(fetched);
  }

  const after = useStore.getState();
  const focus = computeFocusDistance(
    anchorId, after.edgesBySrc, after.edgesByDst, Math.min(depth, 2),
  );
  return { visibleIds: visible, focusDistance: focus, reason: 'navigate' };
}
