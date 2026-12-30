import { symbolHref } from '@/lib/symbolLink';
import CopyButton from './CopyButton';

// SymbolLink opens a symbol on the Graph page. A link is hard to select as
// text, hence the copy button.
//
// It loads the page anew instead of using the router. A router that started on
// /?symbol=<id> stores that address as the one of the Graph page, and leads
// every later link to it, whatever symbol the link names.
export default function SymbolLink({ id }: { id: string }) {
  return (
    <>
      <a
        href={symbolHref(id)}
        title="Show on the Graph page"
        style={{ color: 'var(--accent)', overflowWrap: 'anywhere' }}
      >
        {id}
      </a>
      <CopyButton value={id} name={`symbol ID ${id}`} />
    </>
  );
}
