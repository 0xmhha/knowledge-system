'use client';

import { useEffect, useState } from 'react';
import {
  API,
  type OntologyAssertionDTO,
  type OntologyConceptDTO,
  type OntologyDriftDTO,
  type OntologyRequirementDTO,
  type RecordPage,
} from '@/lib/api';
import { formatRecordTime } from '@/lib/recordTime';
import { searchRows } from '@/lib/recordSearch';
import EmptyRow from './EmptyRow';
import RecordSearch, { RowCount } from './RecordSearch';
import RecordTime from './RecordTime';
import SymbolLink from './SymbolLink';

type Tab = 'concepts' | 'requirements' | 'assertions' | 'drift';

interface OntologyData {
  concepts: RecordPage<OntologyConceptDTO>;
  requirements: RecordPage<OntologyRequirementDTO>;
  assertions: RecordPage<OntologyAssertionDTO>;
  drift: OntologyDriftDTO;
}

export default function OntologyView() {
  const [tab, setTab] = useState<Tab>('concepts');
  const [query, setQuery] = useState('');
  const [data, setData] = useState<OntologyData | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    const api = new API('');
    let cancelled = false;
    (async () => {
      try {
        const [concepts, requirements, assertions, drift] = await Promise.all([
          api.ontologyConcepts(),
          api.ontologyRequirements(),
          api.ontologyAssertions(),
          api.ontologyDrift(),
        ]);
        if (!cancelled) setData({ concepts, requirements, assertions, drift });
      } catch (err) {
        if (!cancelled) setError(String(err));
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
              border: '1px solid var(--control)',
              background: tab === t ? 'var(--accent)' : 'var(--panel)',
              color: tab === t ? 'var(--on-accent)' : 'var(--text)',
              cursor: 'pointer',
              fontSize: 13,
            }}
          >
            {t}
          </button>
        ))}
      </div>

      {!data && !error ? <p>Loading ontology data...</p> : null}
      {error ? <p style={{ color: 'var(--danger)' }}>Error: {error}</p> : null}

      {data ? (
        <>
          <RecordSearch query={query} onQuery={setQuery} />
          {tab === 'concepts' ? <ConceptTable page={data.concepts} query={query} /> : null}
          {tab === 'requirements' ? <RequirementTable page={data.requirements} query={query} /> : null}
          {tab === 'assertions' ? <AssertionTable page={data.assertions} query={query} /> : null}
          {tab === 'drift' ? <DriftTable drift={data.drift} query={query} /> : null}
        </>
      ) : null}
    </div>
  );
}

const termsText = (c: OntologyConceptDTO) => (c.terms || []).map((t) => `${t.lang}:${t.value}`).join(', ');

function ConceptTable({ page, query }: { page: RecordPage<OntologyConceptDTO>; query: string }) {
  const found = searchRows(page, query, (c) => [
    c.concept_id, c.kind, c.pack_id, c.status, termsText(c), c.description, formatRecordTime(c.created_at),
  ]);
  return (
    <>
      <RowCount found={found} />
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border)' }}>
            <th style={{ padding: 8 }}>Concept ID</th>
            <th style={{ padding: 8 }}>Kind</th>
            <th style={{ padding: 8 }}>Pack</th>
            <th style={{ padding: 8 }}>Status</th>
            <th style={{ padding: 8 }}>Terms</th>
            <th style={{ padding: 8 }}>Description</th>
            <th style={{ padding: 8 }}>Created</th>
          </tr>
        </thead>
        <tbody>
          <EmptyRow colSpan={7} found={found} query={query} noData="No concepts in this database." />
          {found.shown.map((c) => (
            <tr key={c.concept_id} style={{ borderBottom: '1px solid var(--border)' }}>
              <td style={{ padding: 8, fontWeight: 600 }}>{c.concept_id}</td>
              <td style={{ padding: 8 }}>{c.kind}</td>
              <td style={{ padding: 8 }}>{c.pack_id || '-'}</td>
              <td style={{ padding: 8 }}>{c.status}</td>
              <td style={{ padding: 8 }}>{termsText(c) || '-'}</td>
              <td style={{ padding: 8 }}>{c.description || '-'}</td>
              <td style={{ padding: 8 }}><RecordTime at={c.created_at} /></td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

function RequirementTable({ page, query }: { page: RecordPage<OntologyRequirementDTO>; query: string }) {
  const found = searchRows(page, query, (r) => [
    r.requirement_id, r.title, r.status, r.statement, formatRecordTime(r.created_at),
  ]);
  return (
    <>
      <RowCount found={found} />
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border)' }}>
            <th style={{ padding: 8 }}>Requirement ID</th>
            <th style={{ padding: 8 }}>Title</th>
            <th style={{ padding: 8 }}>Status</th>
            <th style={{ padding: 8 }}>Statement</th>
            <th style={{ padding: 8 }}>Created</th>
          </tr>
        </thead>
        <tbody>
          <EmptyRow colSpan={5} found={found} query={query} noData="No requirements in this database." />
          {found.shown.map((r) => (
            <tr key={r.requirement_id} style={{ borderBottom: '1px solid var(--border)' }}>
              <td style={{ padding: 8, fontWeight: 600 }}>{r.requirement_id}</td>
              <td style={{ padding: 8 }}>{r.title}</td>
              <td style={{ padding: 8 }}>{r.status}</td>
              <td style={{ padding: 8 }}>{r.statement || '-'}</td>
              <td style={{ padding: 8 }}><RecordTime at={r.created_at} /></td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

function AssertionTable({ page, query }: { page: RecordPage<OntologyAssertionDTO>; query: string }) {
  const found = searchRows(page, query, (a) => [
    a.assertion_id, a.concept_id, a.predicate, a.symbol_id || a.object_id, a.status, a.drift_status,
    formatRecordTime(a.created_at),
  ]);
  return (
    <>
      <RowCount found={found} />
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border)' }}>
            <th style={{ padding: 8 }}>Assertion</th>
            <th style={{ padding: 8 }}>Concept</th>
            <th style={{ padding: 8 }}>Predicate</th>
            <th style={{ padding: 8 }}>Symbol</th>
            <th style={{ padding: 8 }}>Status</th>
            <th style={{ padding: 8 }}>Drift</th>
            <th style={{ padding: 8 }}>Created</th>
          </tr>
        </thead>
        <tbody>
          <EmptyRow colSpan={7} found={found} query={query} noData="No assertions in this database." />
          {found.shown.map((a) => (
            <tr key={a.assertion_id} style={{ borderBottom: '1px solid var(--border)' }}>
              <td style={{ padding: 8, fontWeight: 600 }}>{a.assertion_id}</td>
              <td style={{ padding: 8 }}>{a.concept_id}</td>
              <td style={{ padding: 8 }}>{a.predicate}</td>
              <td style={{ padding: 8 }}>{a.symbol_id ? <SymbolLink id={a.symbol_id} /> : a.object_id || '-'}</td>
              <td style={{ padding: 8 }}>{a.status}</td>
              <td style={{ padding: 8 }}>{a.drift_status}</td>
              <td style={{ padding: 8 }}><RecordTime at={a.created_at} /></td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

function DriftTable({ drift, query }: { drift: OntologyDriftDTO; query: string }) {
  const rows = drift.drifted_assertions;
  // The drift report has no limit, so the loaded rows are all rows.
  const found = searchRows({ rows, matching: rows.length }, query, (a) => [
    a.assertion_id, a.concept_id, a.symbol_id, a.drift_status, formatRecordTime(a.created_at),
  ]);
  return (
    <div>
      <p style={{ fontSize: 13, color: 'var(--sub)' }}>
        Drifted assertions: <b>{rows.length}</b> · Drifted vector chunks:{' '}
        <b>{drift.drifted_chunks.length}</b> · Pending governance decisions:{' '}
        <b>{drift.pending_decisions}</b>
      </p>
      <RowCount found={found} />
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 13 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '2px solid var(--border)' }}>
            <th style={{ padding: 8 }}>Assertion ID</th>
            <th style={{ padding: 8 }}>Concept</th>
            <th style={{ padding: 8 }}>Symbol</th>
            <th style={{ padding: 8 }}>Drift Status</th>
            <th style={{ padding: 8 }}>Created</th>
          </tr>
        </thead>
        <tbody>
          <EmptyRow colSpan={5} found={found} query={query} noData="No drifted assertions." />
          {found.shown.map((a) => (
            <tr key={a.assertion_id} style={{ borderBottom: '1px solid var(--border)' }}>
              <td style={{ padding: 8, fontWeight: 600 }}>{a.assertion_id}</td>
              <td style={{ padding: 8 }}>{a.concept_id}</td>
              <td style={{ padding: 8 }}>{a.symbol_id ? <SymbolLink id={a.symbol_id} /> : '-'}</td>
              <td style={{ padding: 8, color: 'var(--danger)' }}>{a.drift_status}</td>
              <td style={{ padding: 8 }}><RecordTime at={a.created_at} /></td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
