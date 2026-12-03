// Package secrat models security taint, secret leakage, integer overflow,
// test/generated noise exclusion, and anti-slop rationale constraint fixtures (GT-GO-21..25).
package secrat

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
)

// HandleAuditSearch queries audit records using an untrusted query parameter.
// BUG (GT-GO-21): r.URL.Query().Get("node") flows through buildFilter into db.Query
// via fmt.Sprintf without parameterized placeholders.
func HandleAuditSearch(db *sql.DB, r *http.Request) (*sql.Rows, error) {
	node := r.URL.Query().Get("node")
	filter := buildFilter(node)
	query := fmt.Sprintf("SELECT id, status FROM audit_nodes WHERE name = '%s'", filter)
	return db.Query(query)
}

func buildFilter(raw string) string {
	return strings.TrimSpace(raw)
}
