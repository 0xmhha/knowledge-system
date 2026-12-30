import type { FoundRows } from '@/lib/recordSearch';

interface Props {
  colSpan: number;
  found: FoundRows<unknown>;
  query: string;
  // noData is the text for a table that has no rows at all.
  noData: string;
}

// EmptyRow says why a table shows no rows: it has none, or none match the
// search. Without it, both look like a table that failed to load.
export default function EmptyRow({ colSpan, found, query, noData }: Props) {
  if (found.shown.length > 0) return null;
  return (
    <tr>
      <td colSpan={colSpan} style={{ padding: 8, color: 'var(--sub)' }}>
        {found.loaded === 0 ? noData : `No row matches "${query.trim()}".`}
      </td>
    </tr>
  );
}
