// Labels for symbols and source locations where space is short.

// shortSymbolName drops the package or file path of a qualified name:
// "example.com/mod/pkg:Server.Close@pkg/server.go:42" → "Server.Close".
export function shortSymbolName(name: string): string {
  // Titles of commits and documents are sentences, not qualified names.
  if (/\s/.test(name)) return name;
  const bare = name.replace(/@[^@]*:\d+$/, '');
  // Type arguments and parameter lists can contain ':' and '/' of their own.
  const list = bare.search(/[^:/][([]/);
  const end = list < 0 ? bare.length : list;
  const cut = Math.max(bare.lastIndexOf(':', end), bare.lastIndexOf('/', end));
  return bare.slice(cut + 1) || name;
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
