# 외부 패치 후보와 기준별 판정

현재 구현: 불변 패치 등록·시험 실행 결합·기준별 사람 판정·승격과 rollback. 이 절차는 코드를 자동 수정하지 않는다. `TestExecution.pass`와 `CriterionDecision.approved`를 분리하는 [종단 간 설계](https://github.com/0xmhha/knowledge-system/blob/9a39718807ed25a0add30405f7cd1f1ebff4a629/docs/spec-driven/END-TO-END-DESIGN.md)의 검증 경로다.

## 커밋된 Git 후보의 순서 (v2 Pure-Go + v1 역사 절차 참고)

> 참고: 아래 `cks patch` / `cks semantic` v1 명령은 Wave 5에서 `cks setup --engine v2 --hold-for-review --gate-test-bin ...`, `cks knowledge {pending,approve,reject,revoke,audit}`, `cks rollback`으로 대체·통합되었다.

1. 현재 데이터셋 버전을 기준으로 소스 변경을 별도 커밋한다. `cks setup --engine v2 --project-id ID --source-mode committed --version NEXT --hold-for-review --gate-test-bin go --gate-test-arg test --gate-test-arg ./...`로 새 후보를 만든다. 일반 `current`는 바뀌지 않는다.
2. (v1 cks patch register): 두 보관본의 `(origin_id,path,SHA-256)` 차이를 기록했다.
3. (v1 cks semantic build / promote): 검토된 개념→코드→테스트 연결은 v2에서 `cks ontology verify` / `cks ontology load` 및 `cks knowledge approve`로 통합되었다.
4. (v1 cks semantic test / cks patch record-run): 스냅샷 결합 테스트 게이트는 `cks setup --gate-test-bin`이 수행한다.
5. 검토자가 실제 근거를 읽고 `cks knowledge approve` 또는 `cks knowledge reject`로 판정을 남긴다.
6. 검토 완료 후 승격된 버전은 `cks rollback VERSION` 대상으로 사용할 수 있다.

`scripts/wbs-patch-smoke.sh`가 실제 Go AST/CKV/CKG 후보, 정확 테스트 실행, 사람 판정 부재 시 거부, 승격과 왕복 롤백을 mock 임베더로 재생한다. 이 스모크는 조직 정책의 진위나 자연어 품질을 판정하지 않는다. 정확한 테스트 실행의 지원 범위는 현재 커밋된 Git 소스의 Go 테스트다. 다른 프레임워크 및 working-tree/비Git 기준별 실행을 지원한다고 주장하지 않으며 채택하려면 별도 설계·검증이 필요하다. 로컬 `reviewer`는 감사용 ID이며 외부 신원 인증이 아니다.
