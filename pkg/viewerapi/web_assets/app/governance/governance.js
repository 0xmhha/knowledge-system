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
    fetch('/api/v2/governance/pending?status=all').then(function (r) { return r.json(); }),
    fetch('/api/v2/governance/audit-log').then(function (r) { return r.json(); })
  ]).then(function (res) {
    var decisions = res[0].decisions || [];
    var audit = res[1] || {};
    var entries = audit.entries || [];
    var banner = document.getElementById('chain-banner');
    if (banner) {
      banner.textContent = audit.chain_valid
        ? 'Audit Chain Verification: VALID (SHA-256 hash chain verified)'
        : 'Audit Chain Verification: INVALID (' + (audit.chain_error || 'tamper detected') + ')';
      banner.style.background = audit.chain_valid ? '#e6f4ea' : '#fce8e6';
    }
    renderRows('pending-body', decisions, function (d) {
      return [d.decision_id, d.title, d.status, d.proposer, d.reviewer];
    });
    renderRows('audit-body', entries, function (e) {
      return [String(e.audit_id), e.decision_id, e.action, e.actor, e.reason, (e.entry_hash || '').slice(0, 16)];
    });
  }).catch(function (err) {
    var banner = document.getElementById('chain-banner');
    if (banner) banner.textContent = 'Failed to load governance data: ' + String(err);
  });
})();
