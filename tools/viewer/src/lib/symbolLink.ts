// The address of a symbol on the Graph page: /?symbol=<id>.

export const SYMBOL_PARAM = 'symbol';

export function symbolHref(symbolId: string): string {
  return `/?${new URLSearchParams({ [SYMBOL_PARAM]: symbolId })}`;
}
