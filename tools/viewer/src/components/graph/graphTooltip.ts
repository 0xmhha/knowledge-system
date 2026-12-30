import { nodeKindText } from '@/lib/nodeKinds';
import type { GraphNode } from '@/types';

function escapeHtml(s: string): string {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}

export function buildTooltip(node: GraphNode, fs: number): string {
  const t = nodeKindText(node);
  const q = node.qualified_name ?? node.name ?? node.id;
  const f = node.file_path ? `${node.file_path}:${node.start_line ?? 0}` : '—';
  const lang = node.language ?? '';
  const conf = node.confidence ?? '';
  const inDeg = node.in_degree ?? 0;
  const outDeg = node.out_degree ?? 0;
  const usage = (node.usage_score ?? 0).toFixed(2);
  const pr = (node.pagerank ?? 0).toExponential(2);
  const sig = node.signature
    ? `<div style="color:var(--accent);margin-top:4px;font-style:italic;max-width:380px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">${escapeHtml(node.signature)}</div>` : '';
  const community = node.community_id != null
    ? `<div style="color:var(--sub);">community: <span style="color:var(--text)">${node.community_id}${node.topic_label ? ` · ${escapeHtml(node.topic_label)}` : ''}</span></div>` : '';
  const f1 = (11 * fs).toFixed(1);
  const f2 = (12 * fs).toFixed(1);
  const f3 = (10 * fs).toFixed(1);
  return `<div style="pointer-events:none;font-family:ui-monospace,monospace;font-size:${f1}px;line-height:1.4;background:var(--panel);color:var(--text);padding:8px 10px;border:1px solid var(--border);border-radius:4px;max-width:${420 * fs}px;">
<div style="font-size:${f2}px;margin-bottom:4px;"><strong style="color:var(--accent);">${escapeHtml(t)}</strong> <span style="color:var(--text);">${escapeHtml(q)}</span></div>
<div style="color:var(--sub);">📄 ${escapeHtml(f)}</div>${sig}
<div style="color:var(--sub);margin-top:5px;">lang: <span style="color:var(--text)">${escapeHtml(lang)}</span> · conf: <span style="color:var(--text)">${escapeHtml(conf)}</span></div>
<div style="color:var(--sub);">in-edges: <span style="color:var(--text)">${inDeg}</span> · out-edges: <span style="color:var(--text)">${outDeg}</span></div>
<div style="color:var(--sub);">usage: <span style="color:var(--text)">${usage}</span> · pagerank: <span style="color:var(--text)">${pr}</span></div>
${community}
<div style="color:var(--sub);margin-top:6px;font-size:${f3}px;">click to see its connections</div>
</div>`;
}
