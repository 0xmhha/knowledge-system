// Labels for symbols and source locations where space is short.

// splitSymbolName separates the package or file path of a qualified name from
// the name: "example.com/mod/pkg:Server.Close@pkg/server.go:42" →
// "example.com/mod/pkg" and "Server.Close".
function splitSymbolName(name: string): { scope: string; short: string } {
  // Titles of commits and documents are sentences, not qualified names.
  if (/\s/.test(name)) return { scope: '', short: name };
  const bare = name.replace(/@[^@]*:\d+$/, '');
  // Type arguments and parameter lists can contain ':' and '/' of their own.
  const list = bare.search(/[^:/][([]/);
  const end = list < 0 ? bare.length : list;
  const cut = Math.max(bare.lastIndexOf(':', end), bare.lastIndexOf('/', end));
  return { scope: bare.slice(0, Math.max(0, cut)), short: bare.slice(cut + 1) || name };
}

export function shortSymbolName(name: string): string {
  return splitSymbolName(name).short;
}

// symbolScope is the path that shortSymbolName leaves out, or ''.
export function symbolScope(name: string): string {
  return splitSymbolName(name).scope;
}

export function clipLabel(label: string, max: number): string {
  return label.length > max ? `${label.slice(0, max - 1)}…` : label;
}

// fileReference renders "file:start-end". The API leaves the lines out (or sends
// 0) when it does not know them; then only the file is shown.
export function fileReference(file: string, start?: number, end?: number): string {
  if (!start) return file;
  return end && end !== start ? `${file}:${start}-${end}` : `${file}:${start}`;
}
