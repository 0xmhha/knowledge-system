'use client';

import { useEffect, useState } from 'react';
import {
  API,
  type GovernanceAuditLogDTO,
  type GovernanceProposalDTO,
} from '@/lib/api';
import EmptyRow from './EmptyRow';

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
        color: '#8ce99a',
        background: '#132a1c',
      };
    case 'empty':
      return {
        text: 'NOTHING TO VERIFY (the audit log has no hash-chained entries)',
        color: '#d7dae0',
        background: '#2a2d33',
      };
    case 'unavailable':
      return { text: 'NOTHING TO VERIFY (this server has no audit log)', color: '#d7dae0', background: '#2a2d33' };
    default:
      return { text: `INVALID (${audit?.chain_error || 'tamper detected'})`, color: '#ffb4ab', background: '#3a1a1a' };
  }
}

export default function GovernanceView() {
  const [decisions, setDecisions] = useState<GovernanceProposalDTO[]>([]);
  const [audit, setAudit] = useState<GovernanceAuditLogDTO | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    const api = new API('');
    let cancelled = false;
    (async () => {
      try {
        const [d, a] = await Promise.all([
          api.governancePending('all'),
          api.governanceAuditLog(),
        ]);
        if (cancelled) return;
        setDecisions(d);
        setAudit(a);
      } catch (err) {
        if (!cancelled) setError(String(err));
      } finally {
        if (!cancelled) setLoading(false);
      }
    })();
    return () => { cancelled = true; };
  }, []);

  const banner = chainBanner(audit);

  return (
    <div style={{ padding: '20px 24px', height: '100%', overflow: 'auto', fontFamily: 'system-ui, sans-serif' }}>
      <h1 style={{ margin: '0 0 12px 0', fontSize: 18 }}>Governance &amp; Audit Log (Read-Only)</h1>
      {loading ? <p>Loading governance queue...</p> : null}
      {error ? <p style={{ color: '#d93025' }}>Error: {error}</p> : null}

      {!loading && !error ? (
        <>
          <div
            role="status"
            style={{ marginBottom: 16, padding: 12, borderRadius: 8, color: banner.color, background: banner.background, fontSize: 13 }}
          >
            Audit Chain Verification: <b>{banner.text}</b>
          </div>

          <h2 style={{ fontSize: 15, marginTop: 16 }}>Decision Proposals ({decisions.length})</h2>
          <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13, marginBottom: 24 }}>
            <thead>
              <tr style={{ textAlign: 'left', borderBottom: '2px solid #e0e0e0' }}>
                <th style={{ padding: 8 }}>Decision ID</th>
                <th style={{ padding: 8 }}>Title</th>
                <th style={{ padding: 8 }}>Status</th>
                <th style={{ padding: 8 }}>Proposer</th>
                <th style={{ padding: 8 }}>Reviewer</th>
              </tr>
            </thead>
            <tbody>
              {decisions.length === 0 ? <EmptyRow colSpan={5} text="No decision proposals." /> : null}
              {decisions.map((d) => (
                <tr key={d.decision_id} style={{ borderBottom: '1px solid #eee' }}>
                  <td style={{ padding: 8, fontWeight: 600 }}>{d.decision_id}</td>
                  <td style={{ padding: 8 }}>{d.title}</td>
                  <td style={{ padding: 8 }}>{d.status}</td>
                  <td style={{ padding: 8 }}>{d.proposer || '-'}</td>
                  <td style={{ padding: 8 }}>{d.reviewer || '-'}</td>
                </tr>
              ))}
            </tbody>
          </table>

          <h2 style={{ fontSize: 15 }}>Audit Log ({audit?.entries.length || 0})</h2>
          <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
            <thead>
              <tr style={{ textAlign: 'left', borderBottom: '2px solid #e0e0e0' }}>
                <th style={{ padding: 8 }}>Audit ID</th>
                <th style={{ padding: 8 }}>Decision</th>
                <th style={{ padding: 8 }}>Action</th>
                <th style={{ padding: 8 }}>Actor</th>
                <th style={{ padding: 8 }}>Reason</th>
                <th style={{ padding: 8 }}>Entry Hash</th>
              </tr>
            </thead>
            <tbody>
              {(audit?.entries.length || 0) === 0 ? <EmptyRow colSpan={6} text="No audit entries." /> : null}
              {(audit?.entries || []).map((e) => (
                <tr key={e.audit_id} style={{ borderBottom: '1px solid #eee' }}>
                  <td style={{ padding: 8 }}>{e.audit_id}</td>
                  <td style={{ padding: 8, fontWeight: 600 }}>{e.decision_id}</td>
                  <td style={{ padding: 8 }}>{e.action}</td>
                  <td style={{ padding: 8 }}>{e.actor || '-'}</td>
                  <td style={{ padding: 8 }}>{e.reason || '-'}</td>
                  <td style={{ padding: 8, fontFamily: 'monospace', fontSize: 11 }}>{(e.entry_hash || '').slice(0, 16)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      ) : null}
    </div>
  );
}
