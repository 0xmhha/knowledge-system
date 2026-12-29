// EmptyRow says that a table has no data, so an empty table does not look like
// one that failed to load.
export default function EmptyRow({ colSpan, text }: { colSpan: number; text: string }) {
  return (
    <tr>
      <td colSpan={colSpan} style={{ padding: 8, color: '#9aa0a8' }}>{text}</td>
    </tr>
  );
}
