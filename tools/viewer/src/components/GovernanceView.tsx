'use client';

import { useEffect, useState } from 'react';
import {
  API,
  type GovernanceAuditLogDTO,
  type GovernanceProposalDTO,
} from '@/lib/api';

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

  return (
    <div style={{ padding: '20px 24px', height: '100%', overflow: 'auto', fontFamily: 'system-ui, sans-serif' }}>
      <h1 style={{ margin: '0 0 12px 0', fontSize: 18 }}>Governance &amp; Audit Log (Read-Only)</h1>
      {loading ? <p>Loading governance queue...</p> : null}
      {error ? <p style={{ color: '#d93025' }}>Error: {error}</p> : null}

      {!loading && !error ? (
        <>
          <div style={{ marginBottom: 16, padding: 12, borderRadius: 8, background: audit?.chain_valid ? '#e6f4ea' : '#fce8e6', fontSize: 13 }}>
            Audit Chain Verification:{' '}
            <b>{audit?.chain_valid ? 'VALID (SHA-256 hash chain verified)' : `INVALID (${audit?.chain_error || 'tamper detected'})`}</b>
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
