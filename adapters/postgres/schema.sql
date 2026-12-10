-- CKS v2 + v3 PostgreSQL + pgvector Schema
-- Target: PostgreSQL 16+ with pgvector extension

CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE IF NOT EXISTS build_configs (
  config_bit      INTEGER PRIMARY KEY,
  config_id       TEXT NOT NULL UNIQUE,
  build_system    TEXT NOT NULL,
  target_triple   TEXT NOT NULL DEFAULT '',
  toolchain_hash  TEXT NOT NULL DEFAULT '',
  scope_digest    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS view_generations (
  view_gen        BIGSERIAL PRIMARY KEY,
  parent_gen      BIGINT REFERENCES view_generations(view_gen) ON DELETE RESTRICT,
  commit_sha      TEXT NOT NULL DEFAULT '',
  state           TEXT NOT NULL CHECK (state IN ('building', 'active', 'retired')),
  is_incremental  BOOLEAN NOT NULL DEFAULT FALSE,
  created_at      BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS file_blobs (
  file_id         BIGINT PRIMARY KEY,
  view_gen        BIGINT NOT NULL DEFAULT 0,
  file_path       TEXT NOT NULL,
  language        TEXT NOT NULL,
  layer           TEXT NOT NULL CHECK (layer IN ('production', 'test', 'generated', 'outside')),
  sha256          TEXT NOT NULL,
  byte_len        INTEGER NOT NULL,
  line_count      INTEGER NOT NULL,
  content_raw     BYTEA NOT NULL,
  line_offsets    BYTEA NOT NULL,
  UNIQUE (view_gen, file_path)
);
CREATE INDEX IF NOT EXISTS idx_pg_file_blobs_lang_layer ON file_blobs(view_gen, language, layer, file_path);

CREATE TABLE IF NOT EXISTS file_deps (
  view_gen        BIGINT NOT NULL DEFAULT 0,
  src_file_id     BIGINT NOT NULL REFERENCES file_blobs(file_id) ON DELETE CASCADE,
  dep_file_id     BIGINT NOT NULL REFERENCES file_blobs(file_id) ON DELETE CASCADE,
  dep_kind        TEXT NOT NULL DEFAULT 'import',
  PRIMARY KEY (view_gen, src_file_id, dep_file_id)
);
CREATE INDEX IF NOT EXISTS idx_pg_file_deps_rev ON file_deps(view_gen, dep_file_id, src_file_id);

CREATE TABLE IF NOT EXISTS file_trigrams (
  view_gen        BIGINT NOT NULL DEFAULT 0,
  trigram         BYTEA NOT NULL,
  layer           INTEGER NOT NULL,
  posting_roaring BYTEA NOT NULL,
  PRIMARY KEY (view_gen, layer, trigram)
);

CREATE TABLE IF NOT EXISTS symbols (
  sym_pk          BIGINT PRIMARY KEY,
  view_gen        BIGINT NOT NULL DEFAULT 0,
  symbol_id       TEXT NOT NULL,
  language        TEXT NOT NULL,
  kind            TEXT NOT NULL,
  lang_kind       TEXT NOT NULL,
  sub_kind        TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL,
  simple_name     TEXT NOT NULL,
  qualified_name  TEXT NOT NULL,
  file_id         BIGINT REFERENCES file_blobs(file_id) ON DELETE CASCADE,
  start_line      INTEGER NOT NULL DEFAULT 0,
  end_line        INTEGER NOT NULL DEFAULT 0,
  start_byte      INTEGER NOT NULL DEFAULT 0,
  end_byte        INTEGER NOT NULL DEFAULT 0,
  layer           TEXT NOT NULL CHECK (layer IN ('production', 'test', 'generated', 'outside')),
  config_mask     BIGINT NOT NULL DEFAULT 1,
  visibility      TEXT NOT NULL DEFAULT '',
  signature       TEXT NOT NULL DEFAULT '',
  doc_summary     TEXT NOT NULL DEFAULT '',
  search_tokens   TEXT NOT NULL DEFAULT '',
  provenance      INTEGER NOT NULL DEFAULT 5,
  in_degree       INTEGER NOT NULL DEFAULT 0,
  out_degree      INTEGER NOT NULL DEFAULT 0,
  authority       DOUBLE PRECISION NOT NULL DEFAULT 0.0,
  hub             DOUBLE PRECISION NOT NULL DEFAULT 0.0,
  is_reachable    BOOLEAN NOT NULL DEFAULT TRUE,
  attrs_json      TEXT,
  fts_tsv         TSVECTOR GENERATED ALWAYS AS (
    to_tsvector('simple', coalesce(name, '') || ' ' || coalesce(qualified_name, '') || ' ' || coalesce(signature, '') || ' ' || coalesce(doc_summary, '') || ' ' || coalesce(search_tokens, ''))
  ) STORED,
  UNIQUE (view_gen, symbol_id)
);
CREATE INDEX IF NOT EXISTS idx_pg_sym_simple_layer ON symbols(view_gen, layer, lower(simple_name), sym_pk);
CREATE INDEX IF NOT EXISTS idx_pg_sym_qname ON symbols(view_gen, qualified_name, sym_pk);
CREATE INDEX IF NOT EXISTS idx_pg_sym_fts ON symbols USING GIN (fts_tsv);

CREATE TABLE IF NOT EXISTS edges (
  view_gen        BIGINT NOT NULL DEFAULT 0,
  src_pk          BIGINT NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  dst_pk          BIGINT NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  kind_id         INTEGER NOT NULL,
  line            INTEGER NOT NULL DEFAULT 0,
  count           INTEGER NOT NULL DEFAULT 1,
  provenance      INTEGER NOT NULL DEFAULT 5,
  dispatch_kind   TEXT NOT NULL DEFAULT '',
  config_mask     BIGINT NOT NULL DEFAULT 1,
  is_cross_layer  BOOLEAN NOT NULL DEFAULT FALSE,
  PRIMARY KEY (view_gen, src_pk, kind_id, dst_pk, line, dispatch_kind)
);
CREATE INDEX IF NOT EXISTS idx_pg_edges_dst ON edges(view_gen, is_cross_layer, dst_pk, kind_id, src_pk);
CREATE INDEX IF NOT EXISTS idx_pg_edges_src ON edges(view_gen, is_cross_layer, src_pk, kind_id, dst_pk);

CREATE TABLE IF NOT EXISTS stmt_facts (
  owner_pk        BIGINT NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  stmt_ord        INTEGER NOT NULL,
  parent_ord      INTEGER NOT NULL DEFAULT -1,
  fact_kind       INTEGER NOT NULL,
  start_line      INTEGER NOT NULL,
  end_line        INTEGER NOT NULL,
  target_pk       BIGINT,
  flags           INTEGER NOT NULL DEFAULT 0,
  meta_tag        TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner_pk, stmt_ord)
);

CREATE TABLE IF NOT EXISTS unresolved_refs (
  view_gen        BIGINT NOT NULL DEFAULT 0,
  src_pk          BIGINT NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  line            INTEGER NOT NULL,
  written_target  TEXT NOT NULL,
  reason          TEXT NOT NULL CHECK (reason IN ('outside_scope', 'dynamic', 'macro_opaque', 'tool_error', 'no_match')),
  PRIMARY KEY (view_gen, src_pk, line, written_target)
);

CREATE TABLE IF NOT EXISTS reach_index (
  view_gen        BIGINT NOT NULL DEFAULT 0,
  target_pk       BIGINT NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  d1_pks          BYTEA NOT NULL,
  d2_pks          BYTEA NOT NULL,
  d3_count        INTEGER NOT NULL DEFAULT 0,
  truncated       BOOLEAN NOT NULL DEFAULT FALSE,
  landmark_fwd    BYTEA,
  landmark_rev    BYTEA,
  PRIMARY KEY (view_gen, target_pk)
);

CREATE TABLE IF NOT EXISTS change_requests (
  cr_id           TEXT PRIMARY KEY,
  repo            TEXT NOT NULL DEFAULT '',
  pr_number       INTEGER,
  title           TEXT NOT NULL DEFAULT '',
  intent_summary  TEXT NOT NULL DEFAULT '',
  intent_source   TEXT NOT NULL CHECK (intent_source IN ('pr', 'commit_msg', 'adr', 'inferred')),
  author_role     TEXT NOT NULL DEFAULT '',
  committed_at    BIGINT NOT NULL
);

CREATE TABLE IF NOT EXISTS change_request_parents (
  child_cr_id     TEXT NOT NULL REFERENCES change_requests(cr_id) ON DELETE CASCADE,
  parent_cr_id    TEXT NOT NULL REFERENCES change_requests(cr_id) ON DELETE CASCADE,
  PRIMARY KEY (child_cr_id, parent_cr_id)
);

CREATE TABLE IF NOT EXISTS symbol_changes (
  symbol_id       TEXT NOT NULL,
  cr_id           TEXT NOT NULL REFERENCES change_requests(cr_id) ON DELETE CASCADE,
  change_kind     TEXT NOT NULL CHECK (change_kind IN ('added', 'modified', 'renamed', 'deleted')),
  lines_delta     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (symbol_id, cr_id)
);

CREATE TABLE IF NOT EXISTS vector_chunks (
  chunk_id         TEXT PRIMARY KEY,
  source_kind      TEXT NOT NULL CHECK (source_kind IN ('code', 'summary', 'pr', 'commit', 'adr', 'doc', 'invariant', 'policy', 'incident', 'decision')),
  language         TEXT NOT NULL DEFAULT '',
  title            TEXT NOT NULL DEFAULT '',
  body_text        TEXT NOT NULL,
  verified         BOOLEAN NOT NULL DEFAULT FALSE,
  created_at       BIGINT NOT NULL DEFAULT 0,
  embed_model      TEXT NOT NULL DEFAULT '',
  dims             INTEGER NOT NULL DEFAULT 0,
  vec_f32          BYTEA NOT NULL,
  vec_pg           vector,
  context_prefix   TEXT NOT NULL DEFAULT '',
  search_tokens    TEXT NOT NULL DEFAULT '',
  source_path      TEXT NOT NULL DEFAULT '',
  commit_sha       TEXT NOT NULL DEFAULT '',
  pr_number        INTEGER,
  valid_from       BIGINT NOT NULL DEFAULT 0,
  valid_until      BIGINT,
  superseded_by    TEXT,
  recorded_at      BIGINT NOT NULL DEFAULT 0,
  author_type      TEXT NOT NULL DEFAULT 'deterministic',
  rationale_slot   TEXT NOT NULL DEFAULT '',
  linked_code_hash TEXT NOT NULL DEFAULT '',
  drift_status     TEXT NOT NULL DEFAULT 'fresh' CHECK (drift_status IN ('fresh', 'suspect_drift', 'orphaned_drift', 'superseded', 'quarantined_untrusted')),
  vec_int8         BYTEA,
  vec_scale        DOUBLE PRECISION NOT NULL DEFAULT 0.0,
  fts_tsv          TSVECTOR GENERATED ALWAYS AS (
    to_tsvector('simple', coalesce(title, '') || ' ' || coalesce(context_prefix, '') || ' ' || coalesce(search_tokens, ''))
  ) STORED
);
CREATE INDEX IF NOT EXISTS idx_pg_vc_active_kind ON vector_chunks(source_kind, valid_until, superseded_by, valid_from);
CREATE INDEX IF NOT EXISTS idx_pg_vc_fts ON vector_chunks USING GIN (fts_tsv);

CREATE TABLE IF NOT EXISTS chunk_symbol_links (
  chunk_id        TEXT NOT NULL REFERENCES vector_chunks(chunk_id) ON DELETE CASCADE,
  symbol_id       TEXT NOT NULL,
  role            TEXT NOT NULL CHECK (role IN ('defines', 'part_of', 'motivates', 'constrains', 'changes', 'describes', 'tests', 'fixes_regression', 'supersedes', 'warns_against')),
  weight          DOUBLE PRECISION NOT NULL DEFAULT 1.0,
  provenance      TEXT NOT NULL DEFAULT 'deterministic',
  PRIMARY KEY (chunk_id, symbol_id, role)
);
CREATE INDEX IF NOT EXISTS idx_pg_csl_symbol ON chunk_symbol_links(symbol_id, role, weight DESC, chunk_id);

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
  created_at             BIGINT NOT NULL DEFAULT 0,
  reviewed_at            BIGINT,
  reviewer               TEXT NOT NULL DEFAULT '',
  review_note            TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_pg_pending_status ON pending_decisions(status, created_at DESC);

CREATE TABLE IF NOT EXISTS decision_audit_log (
  audit_id       BIGSERIAL PRIMARY KEY,
  decision_id    TEXT NOT NULL REFERENCES pending_decisions(decision_id) ON DELETE CASCADE,
  action         TEXT NOT NULL,
  actor          TEXT NOT NULL DEFAULT '',
  reason         TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  created_at     BIGINT NOT NULL DEFAULT 0,
  prev_hash      TEXT NOT NULL DEFAULT '',
  entry_hash     TEXT NOT NULL DEFAULT '',
  payload_sha256 TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_pg_decision_audit_did ON decision_audit_log(decision_id, created_at DESC);

CREATE OR REPLACE FUNCTION fn_decision_audit_append_only() RETURNS TRIGGER AS $$
BEGIN
  RAISE EXCEPTION 'decision_audit_log is append-only: % forbidden', TG_OP;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_decision_audit_no_mutate ON decision_audit_log;
CREATE TRIGGER trg_decision_audit_no_mutate
BEFORE UPDATE OR DELETE ON decision_audit_log
FOR EACH ROW EXECUTE FUNCTION fn_decision_audit_append_only();

CREATE TABLE IF NOT EXISTS safety_findings (
  finding_id      BIGSERIAL PRIMARY KEY,
  view_gen        BIGINT NOT NULL DEFAULT 0,
  sym_pk          BIGINT NOT NULL REFERENCES symbols(sym_pk) ON DELETE CASCADE,
  category        TEXT NOT NULL CHECK (category IN ('safety', 'liveness', 'security', 'logic', 'resource')),
  rule_id         TEXT NOT NULL,
  severity        TEXT NOT NULL CHECK (severity IN ('critical', 'high', 'medium', 'low')),
  file_line       INTEGER NOT NULL,
  evidence_json   TEXT NOT NULL,
  provenance      INTEGER NOT NULL DEFAULT 4
);

CREATE TABLE IF NOT EXISTS manifest (
  key             TEXT PRIMARY KEY,
  value           TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ontology_concepts (
  concept_id   TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  kind         TEXT NOT NULL,
  description  TEXT NOT NULL DEFAULT '',
  parent_id    TEXT NOT NULL DEFAULT '',
  pack_id      TEXT NOT NULL DEFAULT '',
  pack_version TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT 'proposed',
  reviewed_by  TEXT NOT NULL DEFAULT '',
  attrs_json   TEXT NOT NULL DEFAULT '{}',
  created_at   BIGINT NOT NULL DEFAULT 0,
  updated_at   BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ontology_terms (
  term_id    TEXT PRIMARY KEY,
  concept_id TEXT NOT NULL REFERENCES ontology_concepts(concept_id) ON DELETE CASCADE,
  lang       TEXT NOT NULL DEFAULT 'en',
  value      TEXT NOT NULL,
  norm_value TEXT NOT NULL,
  preferred  BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX IF NOT EXISTS idx_pg_ont_terms_norm ON ontology_terms(norm_value);
CREATE INDEX IF NOT EXISTS idx_pg_ont_terms_concept ON ontology_terms(concept_id);

CREATE TABLE IF NOT EXISTS ontology_requirements (
  requirement_id   TEXT PRIMARY KEY,
  pack_id          TEXT NOT NULL DEFAULT '',
  title            TEXT NOT NULL,
  statement        TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL DEFAULT 'proposed',
  concept_ids_json TEXT NOT NULL DEFAULT '[]',
  criteria_json    TEXT NOT NULL DEFAULT '[]',
  reviewed_by      TEXT NOT NULL DEFAULT '',
  created_at       BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ontology_evidence_spans (
  evidence_id    TEXT PRIMARY KEY,
  kind           TEXT NOT NULL DEFAULT 'code',
  path           TEXT NOT NULL DEFAULT '',
  start_line     INTEGER NOT NULL DEFAULT 0,
  end_line       INTEGER NOT NULL DEFAULT 0,
  content_sha256 TEXT NOT NULL DEFAULT '',
  symbol_id      TEXT NOT NULL DEFAULT '',
  chunk_id       TEXT NOT NULL DEFAULT '',
  created_at     BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS ontology_assertions (
  assertion_id TEXT PRIMARY KEY,
  concept_id   TEXT NOT NULL REFERENCES ontology_concepts(concept_id) ON DELETE CASCADE,
  symbol_id    TEXT NOT NULL DEFAULT '',
  object_id    TEXT NOT NULL DEFAULT '',
  predicate    TEXT NOT NULL,
  confidence   DOUBLE PRECISION NOT NULL DEFAULT 1.0,
  provenance   TEXT NOT NULL DEFAULT '',
  evidence     TEXT NOT NULL DEFAULT '',
  evidence_id  TEXT NOT NULL DEFAULT '',
  status       TEXT NOT NULL DEFAULT 'proposed',
  drift_status TEXT NOT NULL DEFAULT 'fresh',
  reviewed_by  TEXT NOT NULL DEFAULT '',
  created_at   BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_pg_ont_assert_symbol ON ontology_assertions(symbol_id);
CREATE INDEX IF NOT EXISTS idx_pg_ont_assert_concept ON ontology_assertions(concept_id);
CREATE INDEX IF NOT EXISTS idx_pg_ont_assert_status ON ontology_assertions(status);
