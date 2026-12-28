# Scripts Directory Guide

This directory holds operational gate scripts, documentation/ledger checkers, plugin tests, and live reference helpers for `knowledge-system`.

In Wave 6A (`RR-C11`), **516** historical evaluation, acceptance-evidence, and retired v1 scripts were moved into `scripts/archive/`, reducing top-level `.py` files from **563 → 70** (88% reduction) while keeping all active CI, Makefile, plugin, ledger, and live-document scripts at their original paths.

## 1. Script Tiers

| Tier | Total Files | `.py` Files | Location | Scope & Policy |
|---|---:|---:|---|---|
| **Tier 1 (`K1`)** | 33 | 29 | `scripts/` | Active `Makefile`, CI (`.github/workflows/ci.yml`), `REFACTORING-PROGRESS.json` cited scripts, release/SBOM/packaging helpers, and `plugins/knowledge-manager` test suites. Kept at original paths; required to stay runnable on `main`. |
| **Tier 2 (`K2`)** | 45 | 41 | `scripts/` | Live-document-cited scripts that still operate on `main` (e.g., `d04_role_assignment.py` + 24 runtime helper dependencies, `check-handoff-history.py`, `retrieval_*`, `wbs-smoke.sh`, `wbs-patch-smoke.sh`, `requirements.txt`). Kept at original paths. |
| **Archive** | 516 | 493 | `scripts/archive/` | Historical 13-bundle evidence verifiers & test modules (112 modules), legacy v1 input scripts (`eval-policy-security.py`, `eval-adopted-policy.py`, `prepare-policy-security-inputs.py`, `verify-durable-maintenance.py`), and legacy Linux smoke helpers (`Dockerfile.linux-build`, `Dockerfile.linux-runtime-smoke`, `wbs-linux-package-smoke.sh`). |

No Tier 1 or Tier 2 script imports or executes any file under `scripts/archive/`.

## 2. Running Active Scripts (`main`)

```sh
export PYTHONDONTWRITEBYTECODE=1
make docs-check           # scripts/check-docs.py, test_documentation_contract.py, test_package_notice_recipe.py
make refactoring-check    # scripts/check-refactoring-progress.py
make manager-test         # 10 plugins/knowledge-manager unittest suites (272 tests)
make sbom                 # scripts/generate-sbom.py
make boundaries           # scripts/check-boundaries.sh + cmd/archlint
python3 scripts/d04_role_assignment.py
python3 -m unittest discover -s scripts -p 'test_d04_role_assignment.py'
python3 scripts/check-handoff-history.py --restore-generated-inputs
```

## 3. Running Archived Historical Evidence Tests

Historical 13-bundle acceptance tests and `check-operational-acceptance.py` bind to pre-v1-removal artifacts that were retired on `main` (`docs/spec-driven/OPERATIONAL-PREPARATION-RETIRED.json`). Run them from a detached worktree at commit `652ac854` (the last `main` commit before v1 retirement):

```sh
git worktree add --detach /tmp/ks-652ac854 652ac854
(cd /tmp/ks-652ac854 && PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s scripts -p 'test_consumer_opt_in.py')
(cd /tmp/ks-652ac854 && PYTHONDONTWRITEBYTECODE=1 python3 scripts/check-operational-acceptance.py)
git worktree remove --force /tmp/ks-652ac854
```

To restore raw retired bytes from `docs/spec-driven/operational-preparation/`, use commit `2a975e44` as documented in `docs/spec-driven/OPERATIONAL-PREPARATION-RETIRED.json`.

### 13-Bundle Resume Condition

`main` no longer executes `check-operational-acceptance.py` directly against the live tree (and CI never ran it). While the 13-bundle acceptance track remains deferred, edits to `OPERATIONAL-ACCEPTANCE-*.json` on `main` are not validated by the archived checker. **If the 13-bundle acceptance track is resumed**, restore and rebind `check-operational-acceptance.py` against `main` before updating acceptance ledgers.

### Legacy Docker & Linux Smoke Helpers

`scripts/archive/Dockerfile.linux-build`, `scripts/archive/Dockerfile.linux-runtime-smoke`, and `scripts/archive/wbs-linux-package-smoke.sh` are archived historical Linux packaging helpers not referenced by `Makefile`, CI, or product code.

## 4. Tier 1 (`K1`) Hygiene Rules

All new or modified Tier 1 (`K1`) Python scripts must follow these rules:

1. **Standard library only**: Do not import third-party packages outside Python's standard library (currently **0 violations** across all 29 K1 `.py` files).
2. **No bytecode pollution**: Run with `PYTHONDONTWRITEBYTECODE=1` in CI and local automation.
3. **Bounded subprocess calls**: Pass an explicit `timeout=` to every `subprocess.run`, `subprocess.check_output`, `subprocess.check_call`, and `subprocess.call` invocation.
4. **Linting follow-up**: Adopting a version-pinned `ruff` check over Tier 1 scripts is tracked as a follow-up item in `docs/cks-v2/REMAINING-P2-DECISIONS.md`.

### Existing Tier 1 Exceptions (Subprocess `timeout=` Missing)

The following 14 pre-existing Tier 1 scripts contain `subprocess` calls without an explicit `timeout=` argument. Per Wave 6A scope, they are recorded here without modifying behavior and should receive bounded timeouts when next touched:

- `scripts/check-docs.py`
- `scripts/check-refactoring-progress.py`
- `scripts/generate-sbom.py`
- `scripts/package-host.py`
- `scripts/refactoring-eval-input-check.py`
- `scripts/refactoring-eval-run.py`
- `scripts/test_knowledge_manager_review.py`
- `scripts/test_knowledge_manager_source_check.py`
- `scripts/test_knowledge_manager_update_inputs.py`
- `scripts/test_knowledge_manager_update_state.py`
- `scripts/test_knowledge_manager_v2.py`
- `scripts/test_refactoring_eval_run.py`
- `scripts/verify-release.py`
- `scripts/wbs-external-consumer-smoke.py`
