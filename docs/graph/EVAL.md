# CKG Eval

> Supersedes the V0 LLM-baseline harness this file used to describe
> (`ckg eval` with alpha/beta/gamma/delta baselines and an LLM judge).
> That subcommand was excised — the binary stays deterministic; the
> LLM-driven half lives at the agent/session layer. The V0 design and
> its 2026-05 measurement notes remain in this file's git history.

## Run

```bash
go test -count=1 -v ./eval/golden
```

Deterministic graph and multi-language linker verification runs directly against the committed fixture packs in `eval/golden/fixtures/`:

| Step | Command under the hood | Output |
|---|---|---|
| 1. golden suite | `go test -count=1 -v ./eval/golden` | 50-case 4-arm multi-language evaluation |
| 2. compiler verify | `go test -count=1 ./internal/core/verify/...` | compiler ground-truth + incremental parity |
| 3. vector recall | `go test -count=1 -v ./eval/ckvgolden/...` | deterministic recall + INT8 slab latency |

Results and baselines are self-contained inside `eval/golden/` (historical v1 artifacts under legacy graph eval baseline were removed in Wave 5).

## Gate (CI)

```bash
go test -count=1 -v ./eval/golden
```

Fails when accuracy, recall, hallucination, or abstention metrics regress below the golden gate thresholds. The legacy v1 baseline/keyword makefile targets (eval, eval-baseline-update, eval-stablenet-keyword, eval-ckv-mirror) were retired in Wave 5.

CI runs both `eval-gate-graph` and `eval-gate-vector` jobs in `.github/workflows/ci.yml`.

## Related

- Pure-Go v2 domain-knowledge validation: `make check-domain-artifacts`.
- Architecture boundary enforcement: `make boundaries`.
