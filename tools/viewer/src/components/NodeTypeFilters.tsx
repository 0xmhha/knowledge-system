'use client';

import { useCallback, useEffect, useMemo, useState, type RefObject } from 'react';
import { useStore } from '@/store/store';
import {
  NODE_KINDS, NODE_KIND_GROUPS, nodeKindLabel, nodeKindSpec, type NodeKindGroup,
} from '@/lib/nodeKinds';
import ShapeIcon from './ShapeIcon';

const STORAGE_KEY = 'ckg.nodeTypeFiltersCollapsed';

// Default-collapsed: every group. Mirrors EdgeTypeFilters' default
// collapsed state — expanded sublists at panel-min width consume too
// much vertical space and push NodeList off-screen. Users expand a
// group when they want fine-grained per-type control.
const DEFAULT_COLLAPSED: ReadonlyArray<string> =
  NODE_KIND_GROUPS.map(g => g.id);

function loadCollapsed(): Set<string> {
  if (typeof localStorage === 'undefined') return new Set(DEFAULT_COLLAPSED);
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (raw) {
      const arr = JSON.parse(raw);
      if (Array.isArray(arr)) {
        return new Set(arr.filter((x): x is string => typeof x === 'string'));
      }
    }
  } catch { /* ignore */ }
  return new Set(DEFAULT_COLLAPSED);
}

function saveCollapsed(s: Set<string>): void {
  if (typeof localStorage === 'undefined') return;
  try { localStorage.setItem(STORAGE_KEY, JSON.stringify([...s])); }
  catch { /* ignore */ }
}

interface GroupSectionProps {
  group: NodeKindGroup;
  kinds: ReadonlyArray<string>;
  collapsed: boolean;
  onToggleCollapse: () => void;
}

function GroupSection({ group, kinds, collapsed, onToggleCollapse }: GroupSectionProps) {
  const hidden = useStore(s => s.hiddenNodeKinds);
  const setHidden = useStore(s => s.setNodeKindsHidden);

  const shownCount = kinds.filter(k => !hidden.has(k)).length;
  const allOn = shownCount === kinds.length;
  const anyOn = shownCount > 0;

  const groupClass = allOn ? 'all-on' : (anyOn ? 'partial' : 'all-off');
  const groupLabel = allOn ? 'all' : (anyOn ? 'some' : 'none');

  const onGroupToggle = useCallback((ev: React.MouseEvent) => {
    ev.stopPropagation();  // don't trigger collapse
    setHidden(kinds, allOn);
  }, [setHidden, kinds, allOn]);

  return (
    <div className="node-type-group">
      <div className="node-type-group-header" onClick={onToggleCollapse} title={group.description}>
        <span className="node-type-group-arrow">{collapsed ? '▶' : '▼'}</span>
        <span className="node-type-group-label">{group.label}</span>
        <span className="node-type-group-count">{shownCount}/{kinds.length}</span>
        <button
          type="button"
          className={`node-type-group-toggle ${groupClass}`}
          onClick={onGroupToggle}
          title={`Group toggle: currently ${groupLabel}. Click to ${allOn ? 'turn all off' : 'turn all on'}.`}
        >
          {groupLabel}
        </button>
      </div>
      {!collapsed && (
        <div className="node-type-group-types">
          {kinds.map(k => (
            <label key={k}>
              <input
                type="checkbox"
                checked={!hidden.has(k)}
                onChange={ev => setHidden([k], !ev.target.checked)}
              />
              <ShapeIcon kind={k} />
              {nodeKindLabel(k)}
            </label>
          ))}
        </div>
      )}
    </div>
  );
}

interface Props {
  // rootRef lets the navigation strip move the focus to this section.
  rootRef: RefObject<HTMLDivElement>;
}

export default function NodeTypeFilters({ rootRef }: Props) {
  const nodes = useStore(s => s.nodes);
  const hidden = useStore(s => s.hiddenNodeKinds);
  // SSR-safe initial value (all groups collapsed). A useEffect on mount
  // pulls the user's saved state from localStorage so the static
  // export HTML and the hydrated DOM agree on the first render
  // (avoids React #418).
  const [collapsed, setCollapsed] = useState<Set<string>>(() => new Set(DEFAULT_COLLAPSED));
  // mounted flag prevents the post-hydrate setCollapsed from being
  // immediately persisted back over the user's saved value — only
  // user-driven state changes should write to localStorage.
  const [mounted, setMounted] = useState(false);

  useEffect(() => {
    setCollapsed(loadCollapsed());
    setMounted(true);
  }, []);

  useEffect(() => {
    if (mounted) saveCollapsed(collapsed);
  }, [collapsed, mounted]);

  // The panel lists every kind of the table, plus the unknown kinds that are
  // loaded or hidden. The hidden ones have to stay listed: they are not
  // fetched, so the loaded nodes alone would leave no way to show them again.
  const kindsByGroup = useMemo(() => {
    const kinds = new Set(NODE_KINDS.map(k => k.id));
    for (const n of nodes.values()) if (n.type) kinds.add(n.type);
    for (const k of hidden) kinds.add(k);
    const byGroup = new Map<string, string[]>();
    for (const k of kinds) {
      const g = nodeKindSpec(k).group;
      byGroup.set(g, [...(byGroup.get(g) ?? []), k]);
    }
    return byGroup;
  }, [nodes, hidden]);

  const onToggleCollapse = useCallback((id: string) => {
    setCollapsed(prev => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id); else next.add(id);
      return next;
    });
  }, []);

  return (
    <div
      ref={rootRef}
      className="node-type-filters"
      role="group"
      aria-labelledby="node-types-heading"
      tabIndex={-1}
    >
      <div className="node-type-filters-header">
        <h4 id="node-types-heading">Node Types</h4>
      </div>
      {NODE_KIND_GROUPS.filter(g => kindsByGroup.has(g.id)).map(g => (
        <GroupSection
          key={g.id}
          group={g}
          kinds={kindsByGroup.get(g.id) ?? []}
          collapsed={collapsed.has(g.id)}
          onToggleCollapse={() => onToggleCollapse(g.id)}
        />
      ))}
    </div>
  );
}
