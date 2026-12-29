'use client';

import { useEffect, useState } from 'react';
import {
  API,
  type OntologyAssertionDTO,
  type OntologyConceptDTO,
  type OntologyDriftDTO,
  type OntologyRequirementDTO,
} from '@/lib/api';
import EmptyRow from './EmptyRow';

type Tab = 'concepts' | 'requirements' | 'assertions' | 'drift';

export default function OntologyView() {
  const [tab, setTab] = useState<Tab>('concepts');
  const [concepts, setConcepts] = useState<OntologyConceptDTO[]>([]);
  const [requirements, setRequirements] = useState<OntologyRequirementDTO[]>([]);
  const [assertions, setAssertions] = useState<OntologyAssertionDTO[]>([]);
  const [drift, setDrift] = useState<OntologyDriftDTO | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    const api = new API('');
    let cancelled = false;
    (async () => {
      try {
        const [c, r, a, d] = await Promise.all([
          api.ontologyConcepts(),
          api.ontologyRequirements(),
          api.ontologyAssertions(),
          api.ontologyDrift(),
        ]);
        if (cancelled) return;
        setConcepts(c);
        setRequirements(r);
        setAssertions(a);
        setDrift(d);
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
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 16 }}>
        <h1 style={{ margin: 0, fontSize: 18 }}>Ontology Explorer (Read-Only)</h1>
        {(['concepts', 'requirements', 'assertions', 'drift'] as Tab[]).map((t) => (
          <button
            key={t}
            type="button"
            onClick={() => setTab(t)}
            style={{
              padding: '6px 12px',
              borderRadius: 6,
              border: '1px solid #d0d7de',
              background: tab === t ? '#1a73e8' : '#fff',
              color: tab === t ? '#fff' : '#202124',
              cursor: 'pointer',
              fontSize: 13,
            }}
          >
            {t}
          </button>
        ))}
      </div>

      {loading ? <p>Loading ontology data...</p> : null}
      {error ? <p style={{ color: '#d93025' }}>Error: {error}</p> : null}

      {!loading && !error && tab === 'concepts' ? (
        <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
          <thead>
            <tr style={{ textAlign: 'left', borderBottom: '2px solid #e0e0e0' }}>
              <th style={{ padding: 8 }}>Concept ID</th>
              <th style={{ padding: 8 }}>Kind</th>
              <th style={{ padding: 8 }}>Pack</th>
              <th style={{ padding: 8 }}>Status</th>
              <th style={{ padding: 8 }}>Terms</th>
              <th style={{ padding: 8 }}>Description</th>
            </tr>
          </thead>
          <tbody>
            {concepts.length === 0 ? <EmptyRow colSpan={6} text="No concepts in this database." /> : null}
            {concepts.map((c) => (
              <tr key={c.concept_id} style={{ borderBottom: '1px solid #eee' }}>
                <td style={{ padding: 8, fontWeight: 600 }}>{c.concept_id}</td>
                <td style={{ padding: 8 }}>{c.kind}</td>
                <td style={{ padding: 8 }}>{c.pack_id || '-'}</td>
                <td style={{ padding: 8 }}>{c.status}</td>
                <td style={{ padding: 8 }}>
                  {(c.terms || []).map((t) => `${t.lang}:${t.value}`).join(', ') || '-'}
                </td>
                <td style={{ padding: 8 }}>{c.description || '-'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}

      {!loading && !error && tab === 'requirements' ? (
        <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
          <thead>
            <tr style={{ textAlign: 'left', borderBottom: '2px solid #e0e0e0' }}>
              <th style={{ padding: 8 }}>Requirement ID</th>
              <th style={{ padding: 8 }}>Title</th>
              <th style={{ padding: 8 }}>Status</th>
              <th style={{ padding: 8 }}>Statement</th>
            </tr>
          </thead>
          <tbody>
            {requirements.length === 0 ? <EmptyRow colSpan={4} text="No requirements in this database." /> : null}
            {requirements.map((r) => (
              <tr key={r.requirement_id} style={{ borderBottom: '1px solid #eee' }}>
                <td style={{ padding: 8, fontWeight: 600 }}>{r.requirement_id}</td>
                <td style={{ padding: 8 }}>{r.title}</td>
                <td style={{ padding: 8 }}>{r.status}</td>
                <td style={{ padding: 8 }}>{r.statement || '-'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}

      {!loading && !error && tab === 'assertions' ? (
        <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
          <thead>
            <tr style={{ textAlign: 'left', borderBottom: '2px solid #e0e0e0' }}>
              <th style={{ padding: 8 }}>Assertion</th>
              <th style={{ padding: 8 }}>Concept</th>
              <th style={{ padding: 8 }}>Predicate</th>
              <th style={{ padding: 8 }}>Symbol</th>
              <th style={{ padding: 8 }}>Status</th>
              <th style={{ padding: 8 }}>Drift</th>
            </tr>
          </thead>
          <tbody>
            {assertions.length === 0 ? <EmptyRow colSpan={6} text="No assertions in this database." /> : null}
            {assertions.map((a) => (
              <tr key={a.assertion_id} style={{ borderBottom: '1px solid #eee' }}>
                <td style={{ padding: 8, fontWeight: 600 }}>{a.assertion_id}</td>
                <td style={{ padding: 8 }}>{a.concept_id}</td>
                <td style={{ padding: 8 }}>{a.predicate}</td>
                <td style={{ padding: 8 }}>{a.symbol_id || a.object_id || '-'}</td>
                <td style={{ padding: 8 }}>{a.status}</td>
                <td style={{ padding: 8 }}>{a.drift_status}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}

      {!loading && !error && tab === 'drift' && drift ? (
        <div>
          <p style={{ fontSize: 13, color: '#5f6368' }}>
            Drifted assertions: <b>{drift.drifted_assertions.length}</b> · Drifted vector chunks:{' '}
            <b>{drift.drifted_chunks.length}</b> · Pending governance decisions:{' '}
            <b>{drift.pending_decisions}</b>
          </p>
          <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
            <thead>
              <tr style={{ textAlign: 'left', borderBottom: '2px solid #e0e0e0' }}>
                <th style={{ padding: 8 }}>Assertion ID</th>
                <th style={{ padding: 8 }}>Concept</th>
                <th style={{ padding: 8 }}>Symbol</th>
                <th style={{ padding: 8 }}>Drift Status</th>
              </tr>
            </thead>
            <tbody>
              {drift.drifted_assertions.length === 0 ? <EmptyRow colSpan={4} text="No drifted assertions." /> : null}
              {drift.drifted_assertions.map((a) => (
                <tr key={a.assertion_id} style={{ borderBottom: '1px solid #eee' }}>
                  <td style={{ padding: 8, fontWeight: 600 }}>{a.assertion_id}</td>
                  <td style={{ padding: 8 }}>{a.concept_id}</td>
                  <td style={{ padding: 8 }}>{a.symbol_id || '-'}</td>
                  <td style={{ padding: 8, color: '#d93025' }}>{a.drift_status}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
    </div>
  );
}
