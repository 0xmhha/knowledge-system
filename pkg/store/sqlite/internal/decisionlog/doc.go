// Package decisionlog persists governance decisions for the SQLite store: the
// pending_decisions lifecycle (stage, approve, reject, promote, revoke) and the
// SHA-256 hash-chained decision_audit_log. Every state change and its audit row
// commit in one transaction. The hash chain uses spi.AuditPayloadSHA256 and
// spi.AuditEntryHash, so logs written by earlier releases still verify.
package decisionlog
