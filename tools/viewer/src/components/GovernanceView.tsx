'use client';

import { useEffect, useState } from 'react';
import {
  ANY_DECISION_STATUS,
  API,
  DECISION_STATUSES,
  type DecisionStatusFilter,
  type GovernanceAuditLogDTO,
  type GovernanceProposalDTO,
  type RecordPage,
} from '@/lib/api';
import { formatRecordTime } from '@/lib/recordTime';
import { searchRows } from '@/lib/recordSearch';
import CopyButton from './CopyButton';
import EmptyRow from './EmptyRow';
import RecordSearch, { RowCount } from './RecordSearch';
import RecordTime from './RecordTime';

interface ChainBanner { text: string; color: string; background: string }

// chainBanner states what the audit chain verification found. Text and
// background are set together, so the contrast does not depend on the page.
function chainBanner(audit: GovernanceAuditLogDTO | null): ChainBanner {
  const entries = audit?.chain_entries ?? audit?.entries.length ?? 0;
  // Servers without chain_status report an empty log as valid.
  const status = audit?.chain_status
    ?? (audit?.chain_valid ? (entries > 0 ? 'verified' : 'empty') : 'invalid');
  switch (status) {
    case 'verified':
      return {
        text: `VALID (SHA-256 hash chain verified, ${entries} ${entries === 1 ? 'entry' : 'entries'})`,
        color: 'var(--ok)',
        background: 'var(--ok-bg)',
      };
    case 'empty':
      return {
        text: 'NOTHING TO VERIFY (the audit log has no hash-chained entries)',
        color: 'var(--text)',
        background: 'var(--raised)',
      };
    case 'unavailable':
      return { text: 'NOTHING TO VERIFY (this server has no audit log)', color: 'var(--text)', background: 'var(--raised)' };
    default:
      return { text: `INVALID (${audit?.chain_error || 'tamper detected'})`, color: 'var(--danger)', background: 'var(--danger-bg)' };
  }
}

export default function GovernanceView() {
  const [query, setQuery] = useState('');
  const [audit, setAudit] = useState<GovernanceAuditLogDTO | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const log = await new API('').governanceAuditLog();
        if (!cancelled) setAudit(log);
      } catch (err) {
        if (!cancelled) setError(String(err));
      }
    })();
    return () => { cancelled = true; };
  }, []);

  return (
    <div style={{ padding: '20px 24px', height: '100%', overflow: 'auto', fontFamily: 'system-ui, sans-serif' }}>
      <h1 style={{ margin: '0 0 12px 0', fontSize: 18 }}>Governance &amp; Audit Log (Read-Only)</h1>
      {!audit && !error ? <p>Loading audit log...</p> : null}
      {error ? <p style={{ color: 'var(--danger)' }}>Error: {error}</p> : null}
      {audit ? <ChainStatus audit={audit} /> : null}
      <RecordSearch query={query} onQuery={setQuery} />
      <DecisionProposals query={query} />
      {audit ? <AuditLog audit={audit} query={query} /> : null}
    </div>
  );
}

function ChainStatus({ audit }: { audit: GovernanceAuditLogDTO }) {
  const banner = chainBanner(audit);
  return (
    <div
      role="status"
      style={{ marginBottom: 16, padding: 12, borderRadius: 8, color: banner.color, background: banner.background, fontSize: 13 }}
    >
      Audit Chain Verification: <b>{banner.text}</b>
    </div>
  );
}

interface LoadedDecisions {
  status: DecisionStatusFilter;
  page: RecordPage<GovernanceProposalDTO>;
}

// DecisionProposals asks the server for one status instead of filtering the
// loaded rows: the server sends only the newest rows, and an old pending
// decision may not be among them.
function DecisionProposals({ query }: { query: string }) {
  const [status, setStatus] = useState<DecisionStatusFilter>(ANY_DECISION_STATUS);
  const [loaded, setLoaded] = useState<LoadedDecisions | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    setError(null);
    (async () => {
      try {
        const page = await new API('').governancePending(status);
        if (!cancelled) setLoaded({ status, page });
      } catch (err) {
        if (!cancelled) setError(String(err));
      }
    })();
    return () => { cancelled = true; };
  }, [status]);

  return (
    <section style={{ marginBottom: 24 }}>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 12 }}>
        <h2 style={{ fontSize: 15, margin: '16px 0 0' }}>Decision Proposals</h2>
        <label style={{ fontSize: 13 }}>
          Status{' '}
          <select value={status} onChange={(e) => setStatus(e.target.value as DecisionStatusFilter)}>
            {[ANY_DECISION_STATUS, ...DECISION_STATUSES].map((s) => <option key={s} value={s}>{s}</option>)}
          </select>
        </label>
      </div>
      {!loaded && !error ? <p>Loading decisions...</p> : null}
      {error ? <p style={{ color: 'var(--danger)' }}>Error: {error}</p> : null}
      {loaded && !error ? <DecisionTable loaded={loaded} query={query} /> : null}
    </section>
  );
}

function DecisionTable({ loaded: { status, page }, query }: { loaded: LoadedDecisions; query: string }) {
  const found = searchRows(page, query, (d) => [
    d.decision_id, d.title, d.status, d.proposer, d.reviewer,
    formatRecordTime(d.created_at), formatRecordTime(d.reviewed_at),
  ]);
  const noData = status === ANY_DECISION_STATUS ? 'No decision proposals.' : `No ${status} decision proposals.`;
  return (
    <>
      <RowCount found={found} />
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border)' }}>
            <th style={{ padding: 8 }}>Decision ID</th>
            <th style={{ padding: 8 }}>Title</th>
            <th style={{ padding: 8 }}>Status</th>
            <th style={{ padding: 8 }}>Proposer</th>
            <th style={{ padding: 8 }}>Created</th>
            <th style={{ padding: 8 }}>Reviewer</th>
            <th style={{ padding: 8 }}>Reviewed</th>
          </tr>
        </thead>
        <tbody>
          <EmptyRow colSpan={7} found={found} query={query} noData={noData} />
          {found.shown.map((d) => (
            <tr key={d.decision_id} style={{ borderBottom: '1px solid var(--border)' }}>
              <td style={{ padding: 8, fontWeight: 600 }}>{d.decision_id}</td>
              <td style={{ padding: 8 }}>{d.title}</td>
              <td style={{ padding: 8 }}>{d.status}</td>
              <td style={{ padding: 8 }}>{d.proposer || '-'}</td>
              <td style={{ padding: 8 }}><RecordTime at={d.created_at} /></td>
              <td style={{ padding: 8 }}>{d.reviewer || '-'}</td>
              <td style={{ padding: 8 }}><RecordTime at={d.reviewed_at} /></td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

function AuditLog({ audit, query }: { audit: GovernanceAuditLogDTO; query: string }) {
  const rows = audit.entries;
  const found = searchRows({ rows, matching: audit.total_matching ?? rows.length }, query, (e) => [
    String(e.audit_id), e.decision_id, e.action, e.actor, e.reason, e.entry_hash, formatRecordTime(e.created_at),
  ]);
  return (
    <section>
      <h2 style={{ fontSize: 15, margin: 0 }}>Audit Log</h2>
      <RowCount found={found} />
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border)' }}>
            <th style={{ padding: 8 }}>Audit ID</th>
            <th style={{ padding: 8 }}>Decision</th>
            <th style={{ padding: 8 }}>Action</th>
            <th style={{ padding: 8 }}>Actor</th>
            <th style={{ padding: 8 }}>Reason</th>
            <th style={{ padding: 8 }}>Created</th>
            <th style={{ padding: 8 }}>Entry Hash</th>
          </tr>
        </thead>
        <tbody>
          <EmptyRow colSpan={7} found={found} query={query} noData="No audit entries." />
          {found.shown.map((e) => (
            <tr key={e.audit_id} style={{ borderBottom: '1px solid var(--border)' }}>
              <td style={{ padding: 8 }}>{e.audit_id}</td>
              <td style={{ padding: 8, fontWeight: 600 }}>{e.decision_id}</td>
              <td style={{ padding: 8 }}>{e.action}</td>
              <td style={{ padding: 8 }}>{e.actor || '-'}</td>
              <td style={{ padding: 8 }}>{e.reason || '-'}</td>
              <td style={{ padding: 8 }}><RecordTime at={e.created_at} /></td>
              <td style={{ padding: 8, whiteSpace: 'nowrap' }}>
                {e.entry_hash ? <EntryHash hash={e.entry_hash} auditId={e.audit_id} /> : '-'}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}

// EntryHash holds the full hash and clips it with CSS, so that selecting the
// text also copies all of it.
function EntryHash({ hash, auditId }: { hash: string; auditId: number }) {
  return (
    <>
      <span
        title={hash}
        style={{
          display: 'inline-block',
          maxWidth: '17ch',
          overflow: 'hidden',
          textOverflow: 'ellipsis',
          verticalAlign: 'middle',
          userSelect: 'all',
          fontFamily: 'monospace',
          fontSize: 11,
        }}
      >
        {hash}
      </span>
      <CopyButton value={hash} name={`entry hash of audit entry ${auditId}`} />
    </>
  );
}
