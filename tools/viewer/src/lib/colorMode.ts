import { useMemo } from 'react';
import type { ColorMode, GraphNode, NodeId } from '@/types';
import { useStore } from '@/store/store';

function hasCommunities(nodes: ReadonlyMap<NodeId, GraphNode>): boolean {
  for (const n of nodes.values()) if (n.community_id != null) return true;
  return false;
}

// useHasCommunities tells whether the community color mode has data to show.
export function useHasCommunities(): boolean {
  const nodes = useStore(s => s.nodes);
  return useMemo(() => hasCommunities(nodes), [nodes]);
}

// leaveEmptyCommunityMode replaces a restored community mode when no loaded
// node has a community. The preference stays saved for a backend that sends them.
export function leaveEmptyCommunityMode(): void {
  const { nodes, colorMode, setColorMode } = useStore.getState();
  if (colorMode === 'community' && !hasCommunities(nodes)) setColorMode('type');
}

// cycleColorMode moves to the next available mode and saves it.
export function cycleColorMode(): void {
  const { nodes, colorMode, setColorMode } = useStore.getState();
  const modes: ColorMode[] = hasCommunities(nodes) ? ['type', 'lang', 'community'] : ['type', 'lang'];
  const next = modes[(modes.indexOf(colorMode) + 1) % modes.length];
  setColorMode(next);
  try { localStorage.setItem('ckg.colorMode', next); } catch { /* ignore */ }
}
