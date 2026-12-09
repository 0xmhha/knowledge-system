# ADR-019: Fixed 15-Second Future Block Timestamp Drift Bound

- **Constraint ID**: `adr:ADR-019:clock_skew_15s_bft_safety`
- **PR Decision**: `pr:#42:rejected_dynamic_ntp_window`
- **Target Symbols**: `(*BlockValidator).ValidateHeader`, `allowedFutureBlockTimeSeconds`

## Decision Rationale
All BFT validators must agree deterministically on whether a block header's timestamp is valid.
Fixing `allowedFutureBlockTimeSeconds = 15` ensures identical validation across nodes without external clock oracle divergence.

## Rejected Alternative (PR #42)
Dynamic local NTP polling (`rejected_dynamic_ntp_window`) was explicitly rejected because per-node NTP jitter causes consensus state-fork splits.
Never replace the fixed 15s threshold with dynamic local NTP polling.
