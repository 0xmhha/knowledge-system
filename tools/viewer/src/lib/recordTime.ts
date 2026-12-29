// Record times arrive as Unix seconds. A missing value and 0 both mean that no
// time was recorded.
export function recordDate(unixSeconds: number | undefined): Date | null {
  if (!unixSeconds || unixSeconds < 0) return null;
  const date = new Date(unixSeconds * 1000);
  return Number.isNaN(date.getTime()) ? null : date;
}

const twoDigits = (n: number) => String(n).padStart(2, '0');

// formatRecordTime renders local time so that sorting the text sorts the times:
// "2026-12-29 14:05".
export function formatRecordTime(unixSeconds: number | undefined): string {
  const d = recordDate(unixSeconds);
  if (!d) return '-';
  const day = [d.getFullYear(), twoDigits(d.getMonth() + 1), twoDigits(d.getDate())].join('-');
  return `${day} ${twoDigits(d.getHours())}:${twoDigits(d.getMinutes())}`;
}
