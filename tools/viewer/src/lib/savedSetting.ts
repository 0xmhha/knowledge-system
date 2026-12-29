// A saved setting is a choice for the whole page, such as the theme or the text
// size. It is one word in localStorage, which the browser may block.

export function readSetting(key: string): string | null {
  try { return localStorage.getItem(key); } catch { return null; }
}

export function saveSetting(key: string, value: string): void {
  try { localStorage.setItem(key, value); } catch { /* the choice lasts until the page closes */ }
}

// onSettingFromOtherTab calls run when another tab changes the setting. It
// returns the function that ends this.
export function onSettingFromOtherTab(key: string, run: () => void): () => void {
  // The key is null when a tab clears the whole storage.
  const onStorage = (ev: StorageEvent) => {
    if (ev.key === key || ev.key === null) run();
  };
  window.addEventListener('storage', onStorage);
  return () => window.removeEventListener('storage', onStorage);
}
