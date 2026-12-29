import type { GraphNode, GraphEdge, Manifest, HierarchyRow, NodeId } from '@/types';

const asArray = <T,>(v: unknown): T[] => (Array.isArray(v) ? (v as T[]) : []);

const unwrapArray = <T,>(v: unknown, key: string): T[] => {
  if (Array.isArray(v)) return v as T[];
  if (v && typeof v === 'object') {
    const inner = (v as Record<string, unknown>)[key];
    if (Array.isArray(inner)) return inner as T[];
  }
  return [];
};

// RecordPage is one response of a record list. The server sends the newest rows
// up to a limit; matching counts all rows that the request asked for.
export interface RecordPage<T> {
  rows: T[];
  matching: number;
}

function recordPage<T>(body: unknown, key: string): RecordPage<T> {
  const rows = unwrapArray<T>(body, key);
  const matching = (body as { total_matching?: number } | null)?.total_matching;
  return { rows, matching: matching ?? rows.length };
}

// The server rejects a request that names more ids than this (maxPostIDs in
// pkg/viewerapi/graph_handlers.go).
const MAX_IDS_PER_REQUEST = 256;
const MAX_REQUESTS_IN_FLIGHT = 4;
// The server cuts an edge response at this many rows without saying so.
const EDGE_RESPONSE_LIMIT = 50_000;

// postInBatches runs post over the distinct ids in server-sized batches and
// joins the rows in batch order. The first failure stops the remaining
// batches and rejects, so callers never mistake a partial result for all of it.
async function postInBatches<T>(
  ids: ReadonlyArray<NodeId>, post: (batch: NodeId[]) => Promise<T[]>,
): Promise<T[]> {
  const unique = [...new Set(ids)];
  const batches: NodeId[][] = [];
  for (let i = 0; i < unique.length; i += MAX_IDS_PER_REQUEST) {
    batches.push(unique.slice(i, i + MAX_IDS_PER_REQUEST));
  }
  const results: T[][] = new Array(batches.length);
  let next = 0;
  let failed = false;
  const worker = async () => {
    while (!failed && next < batches.length) {
      const i = next++;
      try {
        results[i] = await post(batches[i]);
      } catch (e) {
        failed = true;
        throw e;
      }
    }
  };
  await Promise.all(
    Array.from({ length: Math.min(MAX_REQUESTS_IN_FLIGHT, batches.length) }, worker));
  return results.flat();
}

// Git history nodes are recognised by their qualified name: `commit:<sha>`
// and `hunk:<sha>:<file>:<index>`.
export function isCommitNode(n: GraphNode): boolean {
  return (n.qualified_name ?? '').startsWith('commit:');
}
export function isHunkNode(n: GraphNode): boolean {
  return (n.qualified_name ?? '').startsWith('hunk:');
}

export type TopMetric = 'pagerank' | 'usage';

// ImpactNode is one row in any impact bucket. Mirrors the shape returned
// by pkg/impact.Compute → nodeToImpactEntry on the backend (see
// internal/server/handleImpact and pkg/impact/impact.go). Optional fields
// reflect that some node kinds lack file scope.
export interface ImpactNode {
  id: NodeId;
  type?: string;
  name?: string;
  qname?: string;
  file?: string;
  line?: number;
  confidence?: string;
  signature?: string;
  usage_score?: number;
  citation?: string;
  source?: string;  // present only when include_blobs=1
}

// ImpactBuckets keys mirror pkg/impact bucket order so consumers can
// iterate in a stable shape. Always all six keys (possibly empty arrays).
export interface ImpactBuckets {
  callers: ImpactNode[];
  interface_impact: ImpactNode[];
  type_users: ImpactNode[];
  distributed: ImpactNode[];
  concurrent: ImpactNode[];
  other_refs: ImpactNode[];
}

export interface ImpactSeedSummary {
  id: NodeId;
  type?: string;
  name?: string;
  qname?: string;
  file_path?: string;
  start_line?: number;
  citation?: string;
}

export interface ImpactWarning {
  code?: string;
  node_id?: NodeId;
  qname?: string;
}

export interface ImpactResult {
  depth?: number;
  not_found?: boolean;
  seed?: ImpactSeedSummary;
  seeds?: ImpactSeedSummary[];
  seed_qname?: string;
  seed_file?: string;
  impact?: ImpactBuckets;
  edges?: Array<[NodeId, NodeId, string, number]>;
  totals?: { nodes: number; edges: number; by_group: Record<string, number> };
  metadata?: { warnings: ImpactWarning[] };
}

export interface IAPI {
  hierarchy(kind?: string): Promise<HierarchyRow[]>;
  // nodesOfKind returns up to limit nodes of one kind (an id from
  // lib/nodeKinds.ts).
  nodesOfKind(kind: string, limit: number): Promise<GraphNode[]>;
  // topNodes returns top-N nodes ranked by metric, descending. Used by
  // the viewer boot path so the initial seed contains the hub symbols and
  // 1-hop expansion shows real call/import structure.
  // excludeKinds leaves out whole node kinds before the limit applies, so
  // kinds the user has hidden do not take up the seed.
  topNodes(metric: TopMetric, limit: number, excludeKinds?: ReadonlyArray<string>): Promise<GraphNode[]>;
  // edges returns every edge incident to the given nodes, each once. Any
  // number of ids is fine; the API class splits them to fit the server limit.
  edges(nodeIds: NodeId[]): Promise<GraphEdge[]>;
  // edgeCounts returns total edge count per edge type across the entire
  // graph (no node filter). Powers the viewer's per-group axis weight
  // badges (G1..G6 next to each pill). Returns {} on backends that
  // don't expose /api/edges/counts (older serve) so callers can hide
  // the badges gracefully.
  edgeCounts(): Promise<Record<string, number>>;
  nodesByIds(ids: NodeId[]): Promise<GraphNode[]>;
  blob(nodeId: NodeId): Promise<string>;
  search(q: string): Promise<GraphNode[]>;
  // impact returns the reverse-dependency closure for a seed qname,
  // grouped by impact category (callers, interface_impact, type_users,
  // distributed, concurrent, other_refs). Backed by pkg/impact.Compute on
  // serve mode; static mode rejects with a clear error since the static
  // export bundle does not include the SQLite store needed for arbitrary
  // qname lookups.
  impact(seedQname: string, depth: number): Promise<ImpactResult>;
  // ambiguousNodes returns Hunk + Commit rows whose confidence is
  // AMBIGUOUS — the §11.3 unreachable-history track populated by
  // reflog/fsck. Powers the viewer's Recovery panel; deliberately
  // unfiltered at the HTTP layer so a human operator can browse
  // force-pushed-away commits when an agent overwrites code.
  // Returns [] on backends that don't expose /api/nodes/ambiguous
  // (pre-§11.3 builds) so callers can hide the panel gracefully.
  ambiguousNodes(): Promise<GraphNode[]>;
  // tickets returns the H4 issue-id index aggregated by the server's
  // evidence cache: rows of {issue_id, hunk_count, commit_count,
  // sample_commits}. Powers the viewer's TicketIndex panel; rows
  // are pre-sorted by hunk_count desc so the caller can render
  // top-N directly.
  tickets(limit?: number): Promise<TicketRow[]>;
  // evidence returns the full EvidencePack assembled by H3 — top-K
  // commits with patch text + modifies neighbours. The viewer's
  // ticket-row "patches" button calls this with {issueID} only,
  // which the server interprets as "show the ticket's full footprint
  // sorted by recency" (no BM25 ranking needed). Combine with intent
  // to BM25-rank inside the ticket subset.
  evidence(opts: EvidenceQuery): Promise<EvidencePack>;
}

export interface EvidenceQuery {
  intent?: string;
  issueID?: string;
  seedQname?: string;
  k?: number;
  budgetTokens?: number;
  // offset skips the first N commits in the recency-sorted result.
  // Used by the TicketIndex "Load more" button to walk back through
  // a large ticket without inflating budgetTokens (which would also
  // make every server-side response heavier).
  offset?: number;
}

export interface EvidenceModifies {
  qname: string;
  type: string;
  file_path?: string;
  start_line?: number;
  end_line?: number;
}

export interface EvidenceHunk {
  id: string;
  file_path: string;
  start_line: number;
  end_line: number;
  patch_text: string;
  modifies?: EvidenceModifies[];
}

export interface EvidenceHit {
  commit: { sha: string; subject: string; author_time: number; issue_ids?: string[] };
  hunks: EvidenceHunk[];
}

export interface EvidencePack {
  intent: string;
  hits: EvidenceHit[];
}

export interface TicketRow {
  issue_id: string;
  hunk_count: number;
  commit_count: number;
  sample_commits?: Array<{
    sha: string;
    subject: string;
    author_time: number;
    // top_files surfaces the top-3 most-touched directories of the
    // commit's hunks (e.g. ["crypto/secp256k1", "consensus"]). Lets
    // the viewer hint a ticket's reach before the user fetches the
    // full EvidencePack via the "patches" button. Optional because
    // older backends (pre-9-top-files commit) don't emit it; the UI
    // skips the pill row when the array is empty/undefined.
    top_files?: string[];
  }>;
}

export interface OntologyTermDTO {
  term_id: string;
  concept_id: string;
  lang: string;
  value: string;
  preferred: boolean;
}

export interface OntologyConceptDTO {
  concept_id: string;
  name: string;
  kind: string;
  description?: string;
  parent_id?: string;
  pack_id?: string;
  pack_version?: string;
  status: string;
  reviewed_by?: string;
  created_at: number; // Unix seconds, as are all record times
  terms?: OntologyTermDTO[];
}

export interface OntologyRequirementDTO {
  requirement_id: string;
  pack_id?: string;
  title: string;
  statement?: string;
  status: string;
  concept_ids_json?: string;
  reviewed_by?: string;
  created_at: number;
}

export interface OntologyAssertionDTO {
  assertion_id: string;
  concept_id: string;
  symbol_id?: string;
  object_id?: string;
  predicate: string;
  confidence: number;
  provenance?: string;
  evidence?: string;
  evidence_id?: string;
  status: string;
  drift_status: string;
  created_at: number;
}

export interface OntologyDriftDTO {
  drifted_assertions: OntologyAssertionDTO[];
  drifted_chunks: Array<{ chunk_id: string; source_kind: string; source_path?: string; drift_status: string }>;
  pending_decisions: number;
  total: number;
}

// The statuses that a decision can have, as the database defines them.
export const DECISION_STATUSES = ['pending', 'approved', 'rejected', 'revoked'] as const;
export const ANY_DECISION_STATUS = 'all';
export type DecisionStatusFilter = typeof DECISION_STATUSES[number] | typeof ANY_DECISION_STATUS;

export interface GovernanceProposalDTO {
  decision_id: string;
  title: string;
  body_text: string;
  rationale_slot?: string;
  source_path?: string;
  proposer?: string;
  status: string;
  created_at: number;
  reviewed_at?: number;
  reviewer?: string;
  review_note?: string;
}

export interface GovernanceAuditEntryDTO {
  audit_id: number;
  decision_id: string;
  action: string;
  actor?: string;
  reason?: string;
  created_at: number;
  prev_hash?: string;
  entry_hash?: string;
}

export interface GovernanceAuditLogDTO {
  entries: GovernanceAuditEntryDTO[];
  chain_valid: boolean;
  chain_error?: string;
  chain_status?: 'verified' | 'invalid' | 'empty' | 'unavailable';
  chain_entries?: number;
  total: number;
  total_matching?: number;
}

// [chunk_id, sym, file, category, lang, kind, line, isTest, cluster]; line is 0
// when it is unknown.
export type VectorAtlasMetaTuple = [string, string, string, string, string, string, number, number, number];

export interface VectorAtlasAxisDTO {
  pos: string;
  neg: string;
}

export interface VectorAtlasProjectionDTO {
  n: number;
  xyz: number[];
  meta: VectorAtlasMetaTuple[];
  cluster_labels?: string[];
  dim?: number;
  evr?: number[];
  db?: string;
  model?: string;
  projection?: boolean;
  axes?: VectorAtlasAxisDTO[] | null;
}

export interface VectorSearchHitDTO {
  chunk_id: string;
  symbol?: string;
  // normalized mixes the rank score with the cosine similarity; dense is the
  // cosine similarity itself, absent when the hit was found by words only.
  score: { normalized: number; dense?: number };
  citation: { file: string; start_line?: number; end_line?: number };
  snippet?: string;
  category?: string;
}

export interface VectorSearchResultDTO {
  hits?: VectorSearchHitDTO[];
  query_xyz?: [number, number, number] | null;
  sim?: (number | null)[][] | null;
  metadata?: { mode?: string; tokens_used?: number };
  error?: string;
  stderr?: string;
}

export class API implements IAPI {
  constructor(private base: string = '') {}

  async hierarchy(kind: string = 'pkg'): Promise<HierarchyRow[]> {
    return fetch(`${this.base}/api/hierarchy?kind=${encodeURIComponent(kind)}`).then(r => r.json()).then(asArray<HierarchyRow>);
  }

  async nodesOfKind(kind: string, limit: number): Promise<GraphNode[]> {
    const q = new URLSearchParams({ kind, limit: String(limit) });
    const r = await fetch(`${this.base}/api/v2/graph/nodes?${q}`);
    if (!r.ok) throw new Error(`/api/v2/graph/nodes ${r.status}`);
    return unwrapArray<GraphNode>(await r.json(), 'nodes');
  }

  async topNodes(metric: TopMetric, limit: number, excludeKinds?: ReadonlyArray<string>): Promise<GraphNode[]> {
    const q = new URLSearchParams({ top: metric, limit: String(limit) });
    if (excludeKinds && excludeKinds.length > 0) {
      q.set('exclude', excludeKinds.join(','));
    }
    const r = await fetch(`${this.base}/api/v2/graph/nodes?${q}`);
    if (!r.ok) throw new Error(`/api/v2/graph/nodes ${r.status}`);
    return unwrapArray<GraphNode>(await r.json(), 'nodes');
  }

  async edges(nodeIds: NodeId[]): Promise<GraphEdge[]> {
    const fetchEdges = async (batch: NodeId[]): Promise<GraphEdge[]> => {
      const r = await fetch(`${this.base}/api/v2/graph/edges`, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ node_ids: batch }),
      });
      if (!r.ok) throw new Error(`/api/v2/graph/edges ${r.status}`);
      const found = unwrapArray<GraphEdge>(await r.json(), 'edges');
      if (found.length < EDGE_RESPONSE_LIMIT || batch.length === 1) return found;
      const half = Math.ceil(batch.length / 2);
      return [...await fetchEdges(batch.slice(0, half)), ...await fetchEdges(batch.slice(half))];
    };
    const rows = await postInBatches(nodeIds, fetchEdges);
    // An edge between two batches comes back with both of them.
    const seen = new Set<string>();
    return rows.filter(e => {
      const key = `${e.src}\n${e.dst}\n${e.type}`;
      if (seen.has(key)) return false;
      seen.add(key);
      return true;
    });
  }

  async edgeCounts(): Promise<Record<string, number>> {
    const r = await fetch(`${this.base}/api/v2/graph/edges/counts`);
    if (r.status === 404) return {};
    if (!r.ok) throw new Error(`/api/v2/graph/edges/counts ${r.status}`);
    const v = await r.json();
    if (v && typeof v === 'object' && 'counts' in v && v.counts && typeof v.counts === 'object') {
      return v.counts as Record<string, number>;
    }
    return (v && typeof v === 'object') ? v as Record<string, number> : {};
  }

  async nodesByIds(ids: NodeId[]): Promise<GraphNode[]> {
    return postInBatches(ids, async batch => {
      const r = await fetch(`${this.base}/api/v2/graph/nodes`, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ ids: batch }),
      });
      if (!r.ok) throw new Error(`/api/v2/graph/nodes ${r.status}`);
      return unwrapArray<GraphNode>(await r.json(), 'nodes');
    });
  }

  async blob(nodeId: NodeId): Promise<string> {
    const r = await fetch(`${this.base}/api/v2/graph/blob/${encodeURIComponent(nodeId)}`);
    if (!r.ok) return '';
    return r.text();
  }

  async search(q: string): Promise<GraphNode[]> {
    const r = await fetch(`${this.base}/api/v2/graph/nodes?q=${encodeURIComponent(q)}`);
    if (!r.ok) throw new Error(`/api/v2/graph/nodes ${r.status}`);
    return unwrapArray<GraphNode>(await r.json(), 'nodes');
  }

  async impact(seedQname: string, depth: number): Promise<ImpactResult> {
    const q = new URLSearchParams({ seed_qname: seedQname, depth: String(depth) });
    const r = await fetch(`${this.base}/api/v2/graph/impact?${q}`);
    if (!r.ok) throw new Error(`/api/v2/graph/impact ${r.status}`);
    return await r.json() as ImpactResult;
  }

  async ambiguousNodes(): Promise<GraphNode[]> {
    const r = await fetch(`${this.base}/api/nodes/ambiguous`);
    if (r.status === 404) return [];
    if (!r.ok) throw new Error(`/api/nodes/ambiguous ${r.status}`);
    return asArray<GraphNode>(await r.json());
  }

  async tickets(limit: number = 100): Promise<TicketRow[]> {
    const r = await fetch(`${this.base}/api/tickets?limit=${limit}`);
    if (r.status === 404) return [];
    if (!r.ok) throw new Error(`/api/tickets ${r.status}`);
    return asArray<TicketRow>(await r.json());
  }

  async evidence(opts: EvidenceQuery): Promise<EvidencePack> {
    const q = new URLSearchParams();
    if (opts.intent) q.set('intent', opts.intent);
    if (opts.issueID) q.set('issue_id', opts.issueID);
    if (opts.seedQname) q.set('seed_qname', opts.seedQname);
    if (opts.k != null) q.set('k', String(opts.k));
    if (opts.budgetTokens != null) q.set('budget_tokens', String(opts.budgetTokens));
    if (opts.offset != null) q.set('offset', String(opts.offset));
    const r = await fetch(`${this.base}/api/evidence?${q}`);
    if (!r.ok) throw new Error(`/api/evidence ${r.status}`);
    const v = await r.json();
    return { intent: v?.intent ?? '', hits: asArray<EvidenceHit>(v?.hits) };
  }

  async ontologyConcepts(): Promise<RecordPage<OntologyConceptDTO>> {
    const r = await fetch(`${this.base}/api/v2/ontology/concepts`);
    if (!r.ok) throw new Error(`/api/v2/ontology/concepts ${r.status}`);
    return recordPage<OntologyConceptDTO>(await r.json(), 'concepts');
  }

  async ontologyRequirements(): Promise<RecordPage<OntologyRequirementDTO>> {
    const r = await fetch(`${this.base}/api/v2/ontology/requirements`);
    if (!r.ok) throw new Error(`/api/v2/ontology/requirements ${r.status}`);
    return recordPage<OntologyRequirementDTO>(await r.json(), 'requirements');
  }

  async ontologyAssertions(): Promise<RecordPage<OntologyAssertionDTO>> {
    const r = await fetch(`${this.base}/api/v2/ontology/assertions`);
    if (!r.ok) throw new Error(`/api/v2/ontology/assertions ${r.status}`);
    return recordPage<OntologyAssertionDTO>(await r.json(), 'assertions');
  }

  async ontologyDrift(): Promise<OntologyDriftDTO> {
    const r = await fetch(`${this.base}/api/v2/ontology/drift`);
    if (!r.ok) throw new Error(`/api/v2/ontology/drift ${r.status}`);
    return await r.json() as OntologyDriftDTO;
  }

  async governancePending(status: DecisionStatusFilter): Promise<RecordPage<GovernanceProposalDTO>> {
    const r = await fetch(`${this.base}/api/v2/governance/pending?status=${encodeURIComponent(status)}`);
    if (!r.ok) throw new Error(`/api/v2/governance/pending ${r.status}`);
    return recordPage<GovernanceProposalDTO>(await r.json(), 'decisions');
  }

  async governanceAuditLog(): Promise<GovernanceAuditLogDTO> {
    const r = await fetch(`${this.base}/api/v2/governance/audit-log`);
    if (!r.ok) throw new Error(`/api/v2/governance/audit-log ${r.status}`);
    return await r.json() as GovernanceAuditLogDTO;
  }

  async vectorSearch(q: string, k: string | number, lang: string = ''): Promise<VectorSearchResultDTO> {
    const params = new URLSearchParams({ q, k: String(k), lang });
    const r = await fetch(`${this.base}/api/v2/vector/search?${params}`);
    return await r.json() as VectorSearchResultDTO;
  }

  async vectorAtlasProjection(): Promise<VectorAtlasProjectionDTO> {
    const r = await fetch(`${this.base}/api/v2/vector/atlas-projection`);
    if (!r.ok) throw new Error(`/api/v2/vector/atlas-projection ${r.status}`);
    return await r.json() as VectorAtlasProjectionDTO;
  }
}

export class StaticAPI implements IAPI {
  private nodesCache: GraphNode[] | null = null;
  private edgesCache: GraphEdge[] | null = null;

  async hierarchy(kind: string = 'pkg'): Promise<HierarchyRow[]> {
    const file = kind === 'topic' ? 'topic_tree.json' : 'pkg_tree.json';
    return fetch(`./hierarchy/${file}`).then(r => r.json()).then(v => (v as HierarchyRow[]) || []);
  }

  private async allNodes(): Promise<GraphNode[]> {
    if (!this.nodesCache) this.nodesCache = await concatChunks<GraphNode>('nodes');
    return this.nodesCache;
  }

  private async allEdges(): Promise<GraphEdge[]> {
    if (!this.edgesCache) this.edgesCache = await concatChunks<GraphEdge>('edges');
    return this.edgesCache;
  }

  async nodesOfKind(kind: string, limit: number): Promise<GraphNode[]> {
    const all = await this.allNodes();
    return all.filter(n => n.type === kind).slice(0, limit);
  }

  // topNodes sorts the static-export node set client-side. Mirrors the
  // backend ORDER BY <metric> DESC, id ASC for cross-mode parity, and
  // applies the same excludeKinds filter at the JS layer so static and
  // serve modes stay symmetrical.
  async topNodes(metric: TopMetric, limit: number, excludeKinds?: ReadonlyArray<string>): Promise<GraphNode[]> {
    const all = await this.allNodes();
    const key = metric === 'usage' ? 'usage_score' : 'pagerank';
    const score = (n: GraphNode) => {
      const v = (n as unknown as Record<string, unknown>)[key];
      return typeof v === 'number' ? v : 0;
    };
    let filtered: GraphNode[] = all;
    if (excludeKinds && excludeKinds.length > 0) {
      const exclSet = new Set<string>(excludeKinds);
      // GraphNode.type is optional in the static export shape; nodes
      // missing a type are kept (they can't match any exclude entry).
      filtered = all.filter(n => n.type === undefined || !exclSet.has(n.type));
    }
    return [...filtered].sort((a, b) => {
      const d = score(b) - score(a);
      if (d !== 0) return d;
      return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
    }).slice(0, limit);
  }

  async edges(nodeIds: NodeId[]): Promise<GraphEdge[]> {
    const ids = new Set(nodeIds);
    const all = await this.allEdges();
    return all.filter(e => ids.has(e.src) || ids.has(e.dst));
  }

  async edgeCounts(): Promise<Record<string, number>> {
    const all = await this.allEdges();
    const out: Record<string, number> = {};
    for (const e of all) out[e.type] = (out[e.type] ?? 0) + 1;
    return out;
  }

  async nodesByIds(ids: NodeId[]): Promise<GraphNode[]> {
    if (!ids.length) return [];
    const all = await this.allNodes();
    const want = new Set(ids);
    return all.filter(n => want.has(n.id));
  }

  async blob(nodeId: NodeId): Promise<string> {
    return fetch(`./blobs/${nodeId}.txt`).then(r => r.ok ? r.text() : '');
  }

  async search(_q: string): Promise<GraphNode[]> { return []; }

  async impact(_seedQname: string, _depth: number): Promise<ImpactResult> {
    // Static export mode ships pre-computed JSON chunks but no SQLite
    // store, so impact_of_change (which needs FindSymbol +
    // NeighborhoodByQname) cannot run client-side. Fail fast so
    // NodeDetail can surface a clear "use ckg serve" message instead of
    // silently returning empty buckets.
    throw new Error('impact_of_change unavailable in static export mode (use `ckg serve`)');
  }

  async ambiguousNodes(): Promise<GraphNode[]> {
    // Filter the cached node set client-side — there's no separate
    // ambiguous chunk in the static export bundle. Same shape as the
    // serve API so the Recovery panel doesn't need a mode-aware code
    // path. Returns [] on graphs with no AMBIGUOUS rows.
    const all = await this.allNodes();
    return all.filter(n =>
      (isCommitNode(n) || isHunkNode(n)) && n.confidence === 'AMBIGUOUS');
  }

  async tickets(_limit: number = 100): Promise<TicketRow[]> {
    // Static-export mode does not ship an aggregated ticket index;
    // the viewer hides the TicketIndex panel when the array is
    // empty so this graceful-degrade keeps the static viewer simple.
    return [];
  }

  async evidence(_opts: EvidenceQuery): Promise<EvidencePack> {
    // EvidencePack assembly needs the BM25 corpus + per-blob lookups
    // that only `ckg serve` can provide. Static-export mode returns an
    // empty pack so the TicketIndex "patches" button renders a clear
    // "use ckg serve" message instead of crashing the panel.
    return { intent: '', hits: [] };
  }
}

async function concatChunks<T>(prefix: string): Promise<T[]> {
  const out: T[] = [];
  for (let i = 0; ; i++) {
    const path = `./${prefix}/chunk_${String(i).padStart(4, '0')}.json`;
    let r: Response;
    try { r = await fetch(path); } catch { break; }
    if (!r.ok) break;
    const arr = await r.json();
    if (Array.isArray(arr)) out.push(...arr as T[]);
  }
  return out;
}

// Backend is where this page gets its data: the server, or the files of a
// static export. manifest is null when neither has one.
export interface Backend {
  api: IAPI;
  manifest: Manifest | null;
}

async function fetchManifest(url: string): Promise<Manifest | null> {
  try {
    const r = await fetch(url, { cache: 'no-store' });
    return r.ok ? await r.json() as Manifest : null;
  } catch {
    return null;
  }
}

// The manifest is also the probe that tells the two backends apart, so finding
// the backend already yields it.
async function findBackend(): Promise<Backend> {
  const served = await fetchManifest('/api/v2/manifest');
  if (served) return { api: new API(), manifest: served };
  const exported = await fetchManifest('./manifest.json');
  if (exported) return { api: new StaticAPI(), manifest: exported };
  return { api: new API(), manifest: null };
}

let backend: Promise<Backend> | null = null;

// connectBackend finds the backend once per page load and shares the result.
export function connectBackend(): Promise<Backend> {
  backend ??= findBackend();
  return backend;
}
