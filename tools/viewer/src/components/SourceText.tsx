'use client';

import { useState } from 'react';

// How much of a long source shows at first. The Trace buttons and the filters
// follow it in the same scroll area and have to stay close.
const PREVIEW_LINES = 12;

// SourceText shows the source of a node, a long one shortened at first.
export default function SourceText({ text }: { text: string }) {
  const [isWhole, setIsWhole] = useState(false);
  const lines = text.trimEnd().split('\n');
  const isLong = lines.length > PREVIEW_LINES;
  const shown = isLong && !isWhole ? lines.slice(0, PREVIEW_LINES) : lines;
  return (
    <>
      <pre className="source-text">{shown.join('\n')}</pre>
      {isLong && (
        <button type="button" className="source-toggle" onClick={() => setIsWhole(!isWhole)}>
          {isWhole ? 'Show less' : `Show all ${lines.length} lines`}
        </button>
      )}
    </>
  );
}
