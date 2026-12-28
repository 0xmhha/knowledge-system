#!/usr/bin/env bash
# Model-independent D5 lock/build identity and stale-lock gate (Pure-Go v2).
set -euo pipefail
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
scratch="${KS_KNOWLEDGE_SMOKE_DIR:-$(mktemp -d)}"
src="$scratch/src"
data="$scratch/data"
mkdir -p "$src"
cp "$repo_root/testdata/wbs-smoke/go.mod" "$repo_root/testdata/wbs-smoke/main.go" "$repo_root/testdata/wbs-smoke/README.md" "$src/"
"$repo_root/bin/cks" knowledge init --project-root "$src" --project-id knowledge-fixture > "$scratch/init.json"
"$repo_root/bin/cks" knowledge lock --project-root "$src" > "$scratch/lock-1.json"
"$repo_root/bin/cks" knowledge validate --project-root "$src" > "$scratch/validate-1.json"
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id knowledge-fixture \
  --source-mode snapshot-only --version first --embedder hash > "$scratch/first.log" 2>&1
printf 'status: proposed\n' > "$src/.cks/knowledge/domain/fixture.yaml"
if "$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id knowledge-fixture \
  --source-mode snapshot-only --version stale --embedder hash > "$scratch/stale.log" 2>&1; then
  echo "stale knowledge lock was accepted" >&2; exit 1
fi
"$repo_root/bin/cks" knowledge lock --project-root "$src" > "$scratch/lock-2.json"
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id knowledge-fixture \
  --source-mode snapshot-only --version second --embedder hash > "$scratch/second.log" 2>&1
mkdir -p "$src/vendor/engineering-decisions"
cat > "$src/vendor/engineering-decisions/pack.yaml" <<'YAML'
pack_schema_version: 1
pack_id: engineering.decisions
version: 1.0.0
owner: project
scope: fixture
requires: []
concepts:
  - {id: business-policy, kind: rule, definition: A project business rule.}
  - {id: design-decision, kind: entity, definition: A reviewed design choice.}
relation_types:
  - predicate: motivates
    subject_type: {pack_id: engineering.decisions, local_id: business-policy}
    object_type: {pack_id: engineering.decisions, local_id: design-decision}
    direction: forward
    cardinality: many-to-many
    required_evidence: true
    review_rule: human
constraints: []
competency_questions: ["Which policy governs the transfer?"]
YAML
"$repo_root/bin/cks" knowledge digest --project-root "$src" --source vendor/engineering-decisions > "$scratch/pack-digest.json"
python3 - "$src/.cks/knowledge/manifest.yaml" "$scratch/pack-digest.json" <<'PY'
import json, pathlib, sys
manifest, digest_path = map(pathlib.Path, sys.argv[1:])
digest = json.loads(digest_path.read_text())['sha256']
text = manifest.read_text()
assert 'selected_packs: []' in text
text = text.replace('selected_packs: []', 'selected_packs:\n  - pack_id: engineering.decisions\n    version: 1.0.0\n    source: ./vendor/engineering-decisions\n    sha256: '+digest)
manifest.write_text(text)
PY
cat > "$src/.cks/knowledge/policies/BR-17.yaml" <<'YAML'
id: BR-17
type: {pack_id: engineering.decisions, local_id: business-policy}
statement: Transfers require separate approval.
owner: payments-team
scope: {subsystem: transfers}
effective_from: "2026-01-01"
status: verified
reviewed_by: fixture-reviewer
review_reason: Approved against the project policy source.
visibility: public
conflicts_with: [BR-18]
source_ref: {origin_id: repo, path: .cks/knowledge/policies/BR-17.yaml}
YAML
cat > "$src/.cks/knowledge/policies/BR-18.yaml" <<'YAML'
id: BR-18
type: {pack_id: engineering.decisions, local_id: business-policy}
statement: Transfers do not require separate approval.
owner: payments-team
scope: {subsystem: transfers}
effective_from: "2026-01-01"
status: verified
reviewed_by: fixture-reviewer
review_reason: Retained as a conflicting reviewed source for audit.
visibility: public
conflicts_with: [BR-17]
source_ref: {origin_id: repo, path: .cks/knowledge/policies/BR-18.yaml}
YAML
cat > "$src/.cks/knowledge/decisions/ADR-1.md" <<'MD'
---
id: ADR-1
type: {pack_id: engineering.decisions, local_id: design-decision}
problem: Which transfer approval path should be used?
decision: Require an independent approver.
rationale: Preserve separation of duties.
alternatives: [Single approver]
assumptions: [Approval service is available]
scope: {subsystem: transfers}
date: "2026-01-01"
status: proposed
visibility: public
source_ref: {origin_id: repo, path: .cks/knowledge/decisions/ADR-1.md}
---
# Transfer approval
The proposed decision needs a human review.
MD
cat > "$src/.cks/knowledge/relations/REL-1.yaml" <<'YAML'
id: REL-1
type: {pack_id: engineering.decisions, local_id: motivates}
subject: {id: BR-17, type: {pack_id: engineering.decisions, local_id: business-policy}}
object: {id: ADR-1, type: {pack_id: engineering.decisions, local_id: design-decision}}
status: proposed
visibility: public
source_ref: {origin_id: repo, path: .cks/knowledge/relations/REL-1.yaml}
evidence_refs:
  - {origin_id: repo, path: .cks/knowledge/policies/BR-17.yaml}
  - {origin_id: repo, path: .cks/knowledge/decisions/ADR-1.md}
YAML
"$repo_root/bin/cks" knowledge lock --project-root "$src" > "$scratch/lock-3.json"
"$repo_root/bin/cks" knowledge validate --project-root "$src" > "$scratch/validate-3.json"
"$repo_root/bin/cks" knowledge review --project-root "$src" > "$scratch/review-3.json"
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id knowledge-fixture \
  --source-mode snapshot-only --version third --embedder hash > "$scratch/third.log" 2>&1
"$repo_root/bin/cks" knowledge review --version-dir "$data/third" > "$scratch/review-archived.json"
"$repo_root/bin/cks" knowledge review record --project-root "$src" --version-dir "$data/third" \
  --kind decision --id ADR-1 --decision verified --reviewer fixture-reviewer \
  --reason "Compared the retained ADR with the policy and alternatives." > "$scratch/review-record.json"
"$repo_root/bin/cks" knowledge lock --project-root "$src" > "$scratch/lock-4.json"
"$repo_root/bin/cks" setup --engine v2 --src "$src" --out "$data" --project-id knowledge-fixture \
  --source-mode snapshot-only --version fourth --embedder hash > "$scratch/fourth.log" 2>&1
"$repo_root/bin/cks" knowledge review --version-dir "$data/fourth" > "$scratch/review-fourth.json"
"$repo_root/bin/cks" mcp gen-config --dataset-dir "$data/current" \
  --name knowledge-fixture --source-root "$src" \
  --graph-path "$data/current/graph_v2.db" \
  --sanitize-rules "$repo_root/configs/sanitization_rules.yaml" \
  --out "$scratch/mcp.yaml" > "$scratch/mcp-config.log"
"$repo_root/bin/cks" doctor --src "$src" --dataset "$data" > "$scratch/doctor.json"
echo "Knowledge lock and candidate identity smoke passed: $scratch"
