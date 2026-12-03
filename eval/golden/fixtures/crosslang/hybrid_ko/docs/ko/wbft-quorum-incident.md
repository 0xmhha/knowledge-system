# WBFT 라운드 변경 정족수 미달 및 합의 정지 분석 (Postmortem)

- **관련 심볼**: `(*core).handleRoundChange`, `(*roundChangeSet).Add`, `(*validatorSet).QuorumSize`
- **증상**: 정족수 미달 상태에서 라운드 변경(round change) 메시지가 중복 처리되어 합의(consensus)가 멈추는 현상.

## 원인 요약
`(*core).handleRoundChange`는 수신된 `RoundChangeMsg`를 `(*roundChangeSet).Add`에 누적한 뒤 `(*validatorSet).QuorumSize`와 비교한다.
중복 메시지 재전송 시 라운드 상태 전이 가드가 누락되면 정족수 미달 상태에서 합의 라운드가 진전되지 않는다.
