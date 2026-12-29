'use client';

import { useEffect, useState } from 'react';

const CONFIRMATION_MS = 2000;

type CopyState = 'idle' | 'copied' | 'failed';

const BUTTON_TEXT: Record<CopyState, string> = {
  idle: 'Copy',
  copied: 'Copied',
  failed: 'Cannot copy: select the text',
};

// CopyButton puts value on the clipboard. name completes its accessible name:
// "Copy <name>".
export default function CopyButton({ value, name }: { value: string; name: string }) {
  const [state, setState] = useState<CopyState>('idle');

  useEffect(() => {
    if (state !== 'copied') return;
    const timer = setTimeout(() => setState('idle'), CONFIRMATION_MS);
    return () => clearTimeout(timer);
  }, [state]);

  const copy = async () => {
    try {
      // Browsers leave navigator.clipboard out on plain HTTP pages, except on
      // localhost. The call throws then, as it does when access is denied.
      await navigator.clipboard.writeText(value);
      setState('copied');
    } catch {
      setState('failed');
    }
  };

  return (
    <button
      type="button"
      onClick={copy}
      aria-label={state === 'idle' ? `Copy ${name}` : BUTTON_TEXT[state]}
      style={{
        marginLeft: 8,
        padding: '1px 6px',
        borderRadius: 4,
        border: '1px solid var(--border)',
        background: 'var(--raised)',
        color: 'var(--text)',
        cursor: 'pointer',
        font: '11px system-ui, sans-serif',
      }}
    >
      {BUTTON_TEXT[state]}
    </button>
  );
}
