-- =============================================================================
-- CKS v2 Unified Graph + Vector + History + Safety Schema (SQLite 3.45+)
-- Connection PRAGMAs (applied per connection via DSN in Open / OpenReadOnly):
--   PRAGMA foreign_keys = ON;
--   PRAGMA journal_mode = WAL;
--   PRAGMA synchronous = NORMAL;
--   PRAGMA mmap_size = 268435456;       -- 256 MB mmap for zero-copy read scans
--   PRAGMA cache_size = -65536;         -- 64 MB page cache
--   PRAGMA temp_store = MEMORY;
--   PRAGMA busy_timeout = 5000;
-- =============================================================================

-- 1. Build Configurations & Multi-Generation Control Plane (Incremental + Atomic Swap)
CREATE TABLE IF NOT EXISTS build_configs (
  config_bit      INTEGER PRIMARY KEY,   -- bit position (0..62) for config_mask bitset
  config_id       TEXT NOT NULL UNIQUE,  -- e.g. 'gstable-linux-amd64', 'cargo-default'
  build_system    TEXT NOT NULL,         -- go | cmake | cargo | tsc | gradle | python
  target_triple   TEXT NOT NULL DEFAULT '',
  toolchain_hash  TEXT NOT NULL DEFAULT '',
  scope_digest    TEXT NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS view_generations (
  view_gen        INTEGER PRIMARY KEY AUTOINCREMENT,
  parent_gen      INTEGER REFERENCES view_generations(view_gen) ON DELETE RESTRICT,
  commit_sha      TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL CHECK (state IN ('building', 'active', 'retired')),
  is_incremental  INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);

-- 2. Deduplicated File Storage (1 row per file, compressed; eliminates 84x blob bloat)
CREATE TABLE IF NOT EXISTS file_blobs (
  file_id         INTEGER PRIMARY KEY,
  view_gen        INTEGER NOT NULL DEFAULT 0,
  file_path       TEXT NOT NULL,
  language        TEXT NOT NULL,
  layer           TEXT NOT NULL CHECK (layer IN ('production', 'test', 'generated', 'outside')),
  sha256          TEXT NOT NULL,
  byte_len        INTEGER NOT NULL,
  line_count      INTEGER NOT NULL,
  content_zstd    BLOB NOT NULL,         -- compressed raw source (CKB1 framed)
  line_offsets    BLOB NOT NULL,         -- delta/varint encoded uint32 byte offsets per line
  UNIQUE (view_gen, file_path)
);
CREATE INDEX IF NOT EXISTS idx_file_blobs_lang_layer ON file_blobs(view_gen, language, layer, file_path);

-- File-level dependency graph for exact incremental invalidation (Dependencies() SPI)
CREATE TABLE IF NOT EXISTS file_deps (
  view_gen        INTEGER NOT NULL DEFAULT 0,
  src_file_id     INTEGER NOT NULL REFERENCES file_blobs(file_id) ON DELETE CASCADE,
  dep_file_id     INTEGER NOT NULL REFERENCES file_blobs(file_id) ON DELETE CASCADE,
  dep_kind        TEXT NOT NULL DEFAULT 'import', -- import | include | package_peer | config
  PRIMARY KEY (view_gen, src_file_id, dep_file_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_file_deps_rev ON file_deps(view_gen, dep_file_id, src_file_id);

-- 3. Code Search Trigram Inverted Index (Grep-level Regex Pre-filter in <20ms)
CREATE TABLE IF NOT EXISTS file_trigrams (
  view_gen        INTEGER NOT NULL DEFAULT 0,
  trigram         BLOB NOT NULL,         -- exact 3 bytes (ASCII/UTF-8)
  layer           INTEGER NOT NULL,      -- 0=production, 1=test, 2=generated
  posting_roaring BLOB NOT NULL,         -- Roaring bitmap / delta-varint of sorted file_ids
  PRIMARY KEY (view_gen, layer, trigram)
) WITHOUT ROWID;

-- 4. Declaration-Only Symbols Table (NO Statement/Commit/Hunk bloat)
CREATE TABLE IF NOT EXISTS symbols (
  sym_pk          INTEGER PRIMARY KEY,   -- compact 64-bit surrogate PK (fast integer joins)
  view_gen        INTEGER NOT NULL DEFAULT 0,
  symbol_id       TEXT NOT NULL,         -- Universal SymbolID v2: <lang>:<module>:<path>[#<sig>][@<disamb>]
  language        TEXT NOT NULL,
  kind            TEXT NOT NULL,         -- module|file|type|interface|callable|field|variable|constant|service|message|external|policy|rationale
  lang_kind       TEXT NOT NULL,         -- Go Struct, Rust Trait, Sol Contract, etc.
  sub_kind        TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL,
  simple_name     TEXT NOT NULL,         -- last segment for indexed suffix equi-join
  qualified_name  TEXT NOT NULL,
  file_id         INTEGER REFERENCES file_blobs(file_id) ON DELETE CASCADE,
  start_line      INTEGER NOT NULL DEFAULT 0,
  end_line        INTEGER NOT NULL DEFAULT 0,
  start_byte      INTEGER NOT NULL DEFAULT 0,
  end_byte        INTEGER NOT NULL DEFAULT 0,
  layer           TEXT NOT NULL CHECK (layer IN ('production', 'test', 'generated', 'outside')),
  config_mask     INTEGER NOT NULL DEFAULT 1,  -- bitmask of build_configs
  visibility      TEXT NOT NULL DEFAULT '',
  signature       TEXT NOT NULL DEFAULT '',
  doc_summary     TEXT NOT NULL DEFAULT '',    -- first sentence / concise doc
  search_tokens   TEXT NOT NULL DEFAULT '',    -- camelCase/snake_case pre-split tokens
  provenance      INTEGER NOT NULL DEFAULT 5,  -- ProvenanceTier (1..5)
  in_degree       INTEGER NOT NULL DEFAULT 0,
  out_degree      INTEGER NOT NULL DEFAULT 0,
  authority       REAL NOT NULL DEFAULT 0.0,   -- Provenance-Weighted HITS authority
  hub             REAL NOT NULL DEFAULT 0.0,   -- Provenance-Weighted HITS hub
  is_reachable    INTEGER NOT NULL DEFAULT 1,  -- 1 if reachable from build entrypoints
  attrs_json      TEXT,                        -- NULL when empty; language-specific notes
  UNIQUE (view_gen, symbol_id)
);

-- Bulk-Droppable Covering Indexes (dropped during cold load, rebuilt in one pass)
CREATE INDEX IF NOT EXISTS idx_sym_simple_layer ON symbols(view_gen, layer, simple_name COLLATE NOCASE, sym_pk, kind, file_id);
CREATE INDEX IF NOT EXISTS idx_sym_qname        ON symbols(view_gen, qualified_name, sym_pk);
CREATE INDEX IF NOT EXISTS idx_sym_file_span    ON symbols(view_gen, file_id, start_byte, end_byte, sym_pk);
CREATE INDEX IF NOT EXISTS idx_sym_kind_auth    ON symbols(view_gen, layer, kind, authority DESC, sym_pk);

-- 5. Edges Table with Integer Keys, Provenance, Config Mask & Covering Composite Indexes
-- kind_id maps compactly via Go enum: 1=calls, 2=invokes, 3=dispatches_to, 4=reads_field, 5=writes_field,
-- 6=references, 7=implements, 8=extends, 9=overrides, 10=uses_type, 11=instantiates, 12=spawns,
-- 13=acquires_lock, 14=releases_lock, 15=accessed_under_lock, 16=sends_to, 17=recvs_from, 18=closes,
-- 19=triggers, 20=flows_to, 21=propagates_error, 22=registers, 23=links_to, 24=binds_to,
-- 25=serves, 26=requests, 27=governed_by, 28=tests, 29=imports, 30=defines, ...
CREATE TABLE IF NOT EXISTS edges (
  view_gen        INTEGER NOT NULL DEFAULT 0,
  src_pk          INTEGER NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  dst_pk          INTEGER NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  kind_id         INTEGER NOT NULL,
  line            INTEGER NOT NULL DEFAULT 0,
  count           INTEGER NOT NULL DEFAULT 1,
  provenance      INTEGER NOT NULL DEFAULT 5,  -- ProvenanceTier (1..5)
  dispatch_kind   TEXT NOT NULL DEFAULT '',    -- vta|cha|func_value|closure|propagated|read|write|...
  config_mask     INTEGER NOT NULL DEFAULT 1,
  is_cross_layer  INTEGER NOT NULL DEFAULT 0,  -- 0=both production (fast walk), 1=touches test/outside
  PRIMARY KEY (view_gen, src_pk, kind_id, dst_pk, line, dispatch_kind)
) WITHOUT ROWID;

-- Reverse traversal covering index (Callers / Field Writers / Impact) — eliminates table scan!
CREATE INDEX IF NOT EXISTS idx_edges_dst_cover ON edges(view_gen, is_cross_layer, dst_pk, kind_id, src_pk, line, provenance);
-- Forward traversal filtered by layer & kind (Callees / Dispatches)
CREATE INDEX IF NOT EXISTS idx_edges_src_layer ON edges(view_gen, is_cross_layer, src_pk, kind_id, line, dst_pk, provenance);
-- Type-first scan for global analysis passes (VTA, Lock Propagation, Cross-Lang Linkers)
CREATE INDEX IF NOT EXISTS idx_edges_kind_only ON edges(view_gen, kind_id, src_pk, dst_pk);

-- 6. Compact Statement & Execution-Order Facts (replaces 76.8% Statement nodes in `nodes`!)
CREATE TABLE IF NOT EXISTS stmt_facts (
  owner_pk        INTEGER NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  stmt_ord        INTEGER NOT NULL,            -- 0-based order inside owner callable
  parent_ord      INTEGER NOT NULL DEFAULT -1, -- enclosing if/loop/switch/case/defer/closure
  fact_kind       INTEGER NOT NULL,            -- 1=call_site, 2=if, 3=loop, 4=switch/select, 5=defer, 6=go/spawn, 7=chan_send, 8=chan_recv, 9=lock_acq, 10=lock_rel, 11=field_write, 12=jump/return, 13=closure_arg
  start_line      INTEGER NOT NULL,
  end_line        INTEGER NOT NULL,
  target_pk       INTEGER,                     -- callee / mutex / channel / field / jump target (nullable)
  flags           INTEGER NOT NULL DEFAULT 0,  -- bitmask: in_loop, under_lock, negated_cond, error_branch, alias_approx
  meta_tag        TEXT NOT NULL DEFAULT '',    -- e.g. 'then','else','case','call+go','after_return'
  PRIMARY KEY (owner_pk, stmt_ord)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_stmt_facts_target ON stmt_facts(target_pk, fact_kind, owner_pk) WHERE target_pk IS NOT NULL;

-- 7. Unresolved References Audit Log (explicit recall-gap transparency, Decision D11)
CREATE TABLE IF NOT EXISTS unresolved_refs (
  view_gen        INTEGER NOT NULL DEFAULT 0,
  src_pk          INTEGER NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  line            INTEGER NOT NULL,
  written_target  TEXT NOT NULL,
  reason          TEXT NOT NULL CHECK (reason IN ('outside_scope', 'dynamic', 'macro_opaque', 'tool_error', 'no_match')),
  PRIMARY KEY (view_gen, src_pk, line, written_target)
) WITHOUT ROWID;

-- 8. Precomputed Depth-1..3 Reverse Reachability + ALT Landmarks (Sub-ms Impact & A* Root-Cause)
CREATE TABLE IF NOT EXISTS reach_index (
  view_gen        INTEGER NOT NULL DEFAULT 0,
  target_pk       INTEGER NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  d1_pks          BLOB NOT NULL,         -- packed uint64[] direct production dependents
  d2_pks          BLOB NOT NULL,         -- packed uint64[] depth-2 dependents (capped, truncated flag)
  d3_count        INTEGER NOT NULL DEFAULT 0,
  truncated       INTEGER NOT NULL DEFAULT 0,
  landmark_fwd    BLOB,                  -- 16 x uint16 distances from landmarks (ALT A*)
  landmark_rev    BLOB,                  -- 16 x uint16 distances to landmarks (ALT A*)
  PRIMARY KEY (view_gen, target_pk)
) WITHOUT ROWID;

-- 9. Declaration-Only FTS5 Index (zero Statement/Commit/Hunk noise!)
CREATE VIRTUAL TABLE IF NOT EXISTS symbol_fts USING fts5(
  sym_pk UNINDEXED,
  view_gen UNINDEXED,
  layer UNINDEXED,
  name,
  qualified_name,
  signature,
  doc_summary,
  search_tokens,
  tokenize = 'unicode61 tokenchars ''_'''
);

-- 10. Normalized 3NF Change-Intent History DAG (replaces 110k changed_in & 13.7MB denorm node_prs!)
CREATE TABLE IF NOT EXISTS change_requests (
  cr_id           TEXT PRIMARY KEY,      -- commit sha or 'pr:<repo>#<num>'
  repo            TEXT NOT NULL DEFAULT '',
  pr_number       INTEGER,
  title           TEXT NOT NULL DEFAULT '',
  intent_summary  TEXT NOT NULL DEFAULT '',
  intent_source   TEXT NOT NULL CHECK (intent_source IN ('pr', 'commit_msg', 'adr', 'inferred')),
  author_role     TEXT NOT NULL DEFAULT '',
  committed_at    INTEGER NOT NULL       -- unix epoch seconds (for strict eval anti-leakage cutoff!)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_cr_time ON change_requests(committed_at DESC);

CREATE TABLE IF NOT EXISTS change_request_parents (
  child_cr_id     TEXT NOT NULL REFERENCES change_requests(cr_id) ON DELETE CASCADE,
  parent_cr_id    TEXT NOT NULL REFERENCES change_requests(cr_id) ON DELETE CASCADE,
  PRIMARY KEY (child_cr_id, parent_cr_id)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS symbol_changes (
  symbol_id       TEXT NOT NULL,         -- cross-snapshot stable SymbolID
  cr_id           TEXT NOT NULL REFERENCES change_requests(cr_id) ON DELETE CASCADE,
  change_kind     TEXT NOT NULL CHECK (change_kind IN ('added', 'modified', 'renamed', 'deleted')),
  lines_delta     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (symbol_id, cr_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_sym_changes_cr ON symbol_changes(cr_id, symbol_id);

-- 11. Bidirectional N:M Graph <-> Vector Hybrid Bridge (Decision J1: Rationale, Constraints, Summaries)
CREATE TABLE IF NOT EXISTS vector_chunks (
  chunk_id         TEXT PRIMARY KEY,
  source_kind      TEXT NOT NULL CHECK (source_kind IN ('code', 'summary', 'pr', 'commit', 'adr', 'doc', 'invariant', 'policy', 'incident', 'decision')),
  language         TEXT NOT NULL DEFAULT '',
  title            TEXT NOT NULL DEFAULT '',
  body_text        TEXT NOT NULL,
  verified         INTEGER NOT NULL DEFAULT 0, -- 1 = human/compiler verified constraint
  created_at       INTEGER NOT NULL DEFAULT 0,
  embed_model      TEXT NOT NULL,
  dims             INTEGER NOT NULL,
  vec_f32          BLOB NOT NULL,          -- little-endian float32[] (or sqlite-vec virtual shadow)
  context_prefix   TEXT NOT NULL DEFAULT '',
  search_tokens    TEXT NOT NULL DEFAULT '',
  source_path      TEXT NOT NULL DEFAULT '',
  commit_sha       TEXT NOT NULL DEFAULT '',
  pr_number        INTEGER,
  valid_from       INTEGER NOT NULL DEFAULT 0,
  valid_until      INTEGER,
  superseded_by    TEXT,
  recorded_at      INTEGER NOT NULL DEFAULT 0,
  author_type      TEXT NOT NULL DEFAULT 'deterministic',
  rationale_slot   TEXT NOT NULL DEFAULT '',
  linked_code_hash TEXT NOT NULL DEFAULT '',
  drift_status     TEXT NOT NULL DEFAULT 'fresh' CHECK (drift_status IN ('fresh', 'suspect_drift', 'orphaned_drift', 'superseded', 'quarantined_untrusted')),
  vec_int8         BLOB,
  vec_scale        REAL NOT NULL DEFAULT 0.0
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_vc_active_kind ON vector_chunks(source_kind, valid_until, superseded_by, valid_from);
CREATE INDEX IF NOT EXISTS idx_vc_path_commit ON vector_chunks(source_path, commit_sha);

CREATE VIRTUAL TABLE IF NOT EXISTS vector_chunks_fts USING fts5(
  chunk_id UNINDEXED,
  source_kind UNINDEXED,
  title,
  context_prefix,
  search_tokens,
  tokenize = 'unicode61'
);

CREATE TABLE IF NOT EXISTS chunk_symbol_links (
  chunk_id        TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
  symbol_id       TEXT NOT NULL,         -- joins to symbols.symbol_id
  role            TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests', 'fixes_regression', 'supersedes', 'warns_against')),
  weight          REAL NOT NULL DEFAULT 1.0,
  provenance      TEXT NOT NULL DEFAULT 'deterministic', -- deterministic | git_hunk | human_verified | llm_cited
  PRIMARY KEY (chunk_id, symbol_id, role)
) WITHOUT ROWID;
-- Fast Graph -> Vector reverse lookup ("fetch all constraints & rationales for this symbol!")
CREATE INDEX IF NOT EXISTS idx_csl_symbol_role ON chunk_symbol_links(symbol_id, role, weight DESC, chunk_id);

-- 11b. Wave V3 Governance Tables (Pending Decisions & Audit Log)
CREATE TABLE IF NOT EXISTS pending_decisions (
  decision_id            TEXT PRIMARY KEY,
  title                  TEXT NOT NULL DEFAULT '',
  body_text              TEXT NOT NULL,
  rationale_slot         TEXT NOT NULL DEFAULT '',
  symbol_ids_json        TEXT NOT NULL DEFAULT '[]',
  supersedes_chunk_id    TEXT NOT NULL DEFAULT '',
  source_path            TEXT NOT NULL DEFAULT '',
  commit_sha             TEXT NOT NULL DEFAULT '',
  proposer               TEXT NOT NULL DEFAULT '',
  status                 TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'revoked')),
  conflict_warnings_json TEXT NOT NULL DEFAULT '[]',
  content_sha256         TEXT NOT NULL DEFAULT '',
  created_at             INTEGER NOT NULL DEFAULT 0,
  reviewed_at            INTEGER,
  reviewer               TEXT NOT NULL DEFAULT '',
  review_note            TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_pending_status ON pending_decisions(status, created_at DESC);

CREATE TABLE IF NOT EXISTS decision_audit_log (
  audit_id       INTEGER PRIMARY KEY AUTOINCREMENT,
  decision_id    TEXT NOT NULL REFERENCES pending_decisions(decision_id) ON DELETE CASCADE,
  action         TEXT NOT NULL,
  actor          TEXT NOT NULL DEFAULT '',
  reason         TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_decision_audit_did ON decision_audit_log(decision_id, created_at DESC);

CREATE TRIGGER IF NOT EXISTS trg_decision_audit_no_update
BEFORE UPDATE ON decision_audit_log
BEGIN
  SELECT RAISE(ABORT, 'decision_audit_log is append-only: UPDATE forbidden');
END;

CREATE TRIGGER IF NOT EXISTS trg_decision_audit_no_delete
BEFORE DELETE ON decision_audit_log
BEGIN
  SELECT RAISE(ABORT, 'decision_audit_log is append-only: DELETE forbidden');
END;

-- 12. Deterministic Safety, Liveness, Logic & Security Findings Overlay
CREATE TABLE IF NOT EXISTS safety_findings (
  finding_id      INTEGER PRIMARY KEY AUTOINCREMENT,
  view_gen        INTEGER NOT NULL DEFAULT 0,
  sym_pk          INTEGER NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  category        TEXT NOT NULL CHECK (category IN ('safety', 'liveness', 'security', 'logic', 'resource')),
  rule_id         TEXT NOT NULL,         -- e.g. LOCK_ORDER_INVERSION, UNPROTECTED_WRITE, GOROUTINE_LEAK, TAINT_SQLI, SHADOW_ERR
  severity        TEXT NOT NULL CHECK (severity IN ('critical', 'high', 'medium', 'low')),
  file_line       INTEGER NOT NULL,
  evidence_json   TEXT NOT NULL,         -- exact witness path (lock A->B, taint source->sink, etc.)
  provenance      INTEGER NOT NULL DEFAULT 4
);
CREATE INDEX IF NOT EXISTS idx_findings_sym ON safety_findings(view_gen, sym_pk, severity);

-- 13. Build & Freshness Manifest
CREATE TABLE IF NOT EXISTS manifest (
  key             TEXT PRIMARY KEY,
  value           TEXT NOT NULL
) WITHOUT ROWID;
