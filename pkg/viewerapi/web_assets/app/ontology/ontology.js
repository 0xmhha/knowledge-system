(function () {
  function cell(tr, text) {
    var td = document.createElement('td');
    td.textContent = text || '-';
    tr.appendChild(td);
  }

  function renderRows(tbodyId, rows, mapCols) {
    var tbody = document.getElementById(tbodyId);
    if (!tbody) return;
    tbody.textContent = '';
    rows.forEach(function (row) {
      var tr = document.createElement('tr');
      mapCols(row).forEach(function (val) { cell(tr, val); });
      tbody.appendChild(tr);
    });
  }

  Promise.all([
    fetch('/api/v2/ontology/concepts').then(function (r) { return r.json(); }),
    fetch('/api/v2/ontology/requirements').then(function (r) { return r.json(); }),
    fetch('/api/v2/ontology/assertions').then(function (r) { return r.json(); }),
    fetch('/api/v2/ontology/drift').then(function (r) { return r.json(); })
  ]).then(function (res) {
    var concepts = res[0].concepts || [];
    var reqs = res[1].requirements || [];
    var asserts = res[2].assertions || [];
    var drift = res[3] || {};
    var summary = document.getElementById('summary');
    if (summary) {
      summary.textContent =
        'Concepts: ' + concepts.length +
        ' · Requirements: ' + reqs.length +
        ' · Assertions: ' + asserts.length +
        ' · Drifted: ' + (drift.total || 0);
    }
    renderRows('concepts-body', concepts, function (c) {
      var terms = (c.terms || []).map(function (t) { return t.lang + ':' + t.value; }).join(', ');
      return [c.concept_id, c.kind, c.status, terms, c.description];
    });
    renderRows('requirements-body', reqs, function (r) {
      return [r.requirement_id, r.title, r.status, r.statement];
    });
    renderRows('assertions-body', asserts, function (a) {
      return [a.assertion_id, a.concept_id, a.predicate, a.symbol_id || a.object_id, a.status, a.drift_status];
    });
  }).catch(function (err) {
    var summary = document.getElementById('summary');
    if (summary) summary.textContent = 'Failed to load ontology data: ' + String(err);
  });
})();
