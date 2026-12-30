import './globals.css';
import type { Metadata } from 'next';
import AppNav from '@/components/AppNav';
import { TEXT_SIZE_SCRIPT } from '@/lib/textSize';
import { THEME_SCRIPT } from '@/lib/theme';

export const metadata: Metadata = {
  title: 'Knowledge System Dashboard',
  description: 'Code knowledge graph + vector atlas dashboard',
};

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    // The scripts change <html> before React compares it with its own output.
    <html lang="en" suppressHydrationWarning>
      <head>
        <script dangerouslySetInnerHTML={{ __html: THEME_SCRIPT }} />
        <script dangerouslySetInnerHTML={{ __html: TEXT_SIZE_SCRIPT }} />
      </head>
      {/* Flex column: the shared nav takes a fixed strip and the routed viewer
          fills the rest. The viewers size against this height:100% content
          area (not the raw viewport), so adding the nav does not overflow
          their layouts. In a window too small for them that area scrolls, and
          the nav stays. */}
      <body>
        <div style={{ display: 'flex', flexDirection: 'column', height: '100%' }}>
          <AppNav />
          <div style={{ flex: 1, minHeight: 0, position: 'relative', overflow: 'auto' }}>{children}</div>
        </div>
      </body>
    </html>
  );
}
