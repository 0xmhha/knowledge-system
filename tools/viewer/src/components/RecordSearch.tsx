import type { FoundRows } from '@/lib/recordSearch';

const count = (n: number) => n.toLocaleString('en-US');

interface RecordSearchProps {
  query: string;
  onQuery: (query: string) => void;
}

// RecordSearch is the text box that filters the tables of a record page.
export default function RecordSearch({ query, onQuery }: RecordSearchProps) {
  return (
    <input
      type="search"
      aria-label="Search rows"
      placeholder="Search rows by any column or full ID"
      value={query}
      onChange={(e) => onQuery(e.target.value)}
      style={{
        width: '100%',
        maxWidth: 420,
        boxSizing: 'border-box',
        padding: '6px 10px',
        borderRadius: 6,
        border: '1px solid var(--control)',
        background: 'var(--panel)',
        color: 'var(--text)',
        fontSize: 13,
      }}
    />
  );
}

// RowCount says how many rows a table shows, and when the server sent only a
// part of them. The server sends the newest rows first.
export function RowCount({ found }: { found: FoundRows<unknown> }) {
  const { shown, loaded, matching } = found;
  return (
    <p aria-live="polite" style={{ margin: '8px 0', fontSize: 12, color: 'var(--sub)' }}>
      {count(shown.length)} of {count(loaded)} rows
      {matching > loaded
        ? `. Only the first ${count(loaded)} of ${count(matching)} are loaded, newest first. Search covers the loaded rows.`
        : ''}
    </p>
  );
}
