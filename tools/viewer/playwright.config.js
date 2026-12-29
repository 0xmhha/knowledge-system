// Minimal Playwright config for the cks viewer E2E suite.
import process from 'node:process';

export default {
  testDir: './tests',
  timeout: 60000,
  use: {
    baseURL: process.env.VIEWER_BASE_URL || 'http://127.0.0.1:8787',
    headless: true,
    // Some specs look for exact colors on the canvas.
    colorScheme: 'dark',
  },
};
