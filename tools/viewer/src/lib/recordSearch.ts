import type { RecordPage } from '@/lib/api';

// FoundRows is what a search leaves of the loaded rows.
export interface FoundRows<T> {
  shown: T[];
  loaded: number;
  // matching counts the rows in the database, including those that are not loaded.
  matching: number;
}

// searchRows keeps the rows in which one of the texts contains the query,
// ignoring case. texts returns what the table shows, with IDs in full.
export function searchRows<T>(
  page: RecordPage<T>, query: string, texts: (row: T) => ReadonlyArray<string | undefined>,
): FoundRows<T> {
  const needle = query.trim().toLowerCase();
  const shown = needle
    ? page.rows.filter((row) => texts(row).some((text) => text?.toLowerCase().includes(needle)))
    : page.rows;
  return { shown, loaded: page.rows.length, matching: page.matching };
}
