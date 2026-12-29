'use client';

import { useLayoutEffect, useRef } from 'react';
import { useStore } from '@/store/store';

const STORAGE_KEY = 'ckg.firstTimeSeen';

// HINTS is the four-line greeting shown the first time a user lands on
// the viewer. Co-located here so a future copy edit stays in one place.
// Order is "what to look at" → "what to interact with" → "what to type"
// → "how to get back" — i.e. the journey of first navigation.
const HINTS: Array<[string, string]> = [
  ['Click', 'a node to see its connections'],
  ['Pills', 'use the 6 graph pills to toggle edge types'],
  ['Search', 'press / to search, ? for help'],
  ['Home', '🏠 to return to root view'],
];

// FirstTimeOverlay shows the onboarding card once per browser.
export default function FirstTimeOverlay() {
  const seen = useStore(s => s.firstTimeSeen);
  const setSeen = useStore(s => s.setFirstTimeSeen);

  if (seen) return null;

  const dismiss = () => {
    try {
      if (typeof localStorage !== 'undefined') {
        localStorage.setItem(STORAGE_KEY, '1');
      }
    } catch { /* localStorage may be blocked */ }
    setSeen(true);
  };

  return <WelcomeDialog onClose={dismiss} />;
}

// WelcomeDialog is a native modal dialog: the browser keeps the focus inside,
// closes it on Escape, and returns the focus to where it was. It covers the
// whole window, so a click anywhere closes it.
function WelcomeDialog({ onClose }: { onClose: () => void }) {
  const dialogRef = useRef<HTMLDialogElement>(null);

  // Before the first paint: a click on a dialog that is not open yet is lost.
  useLayoutEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog || dialog.open) return;
    dialog.showModal();
    return () => dialog.close();
  }, []);

  // In development React can run the effect again. The event of the close in
  // between arrives when the dialog is open again.
  const handleClose = () => { if (!dialogRef.current?.open) onClose(); };

  return (
    <dialog
      ref={dialogRef}
      className="first-time-overlay"
      aria-label="Welcome — first time hints"
      onClose={handleClose}
      onClick={() => dialogRef.current?.close()}
      // The page listens for its shortcuts on the window. They must not act on
      // the graph behind the dialog.
      onKeyDown={e => e.stopPropagation()}
    >
      <div className="first-time-card">
        <div className="first-time-title">Welcome to ckg viewer</div>
        <div className="first-time-subtitle">
          A code knowledge graph — explore your codebase as a network of
          symbols, types, and call relationships.
        </div>
        <ul className="first-time-list">
          {HINTS.map(([key, desc]) => (
            <li key={key} className="first-time-item">
              <span className="first-time-key">{key}</span>
              <span className="first-time-desc">{desc}</span>
            </li>
          ))}
        </ul>
        <button type="button" className="first-time-close">Got it</button>
        <div className="first-time-dismiss">or click anywhere to dismiss</div>
      </div>
    </dialog>
  );
}
