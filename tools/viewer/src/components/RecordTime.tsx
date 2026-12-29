import { formatRecordTime, recordDate } from '@/lib/recordTime';

// RecordTime shows when a record was written: local time in the table, the full
// ISO time on hover.
export default function RecordTime({ at }: { at?: number }) {
  const iso = recordDate(at)?.toISOString();
  if (!iso) return <>{formatRecordTime(at)}</>;
  return <time dateTime={iso} title={iso} style={{ whiteSpace: 'nowrap' }}>{formatRecordTime(at)}</time>;
}
