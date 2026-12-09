package persist

import (
	"fmt"

	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

// BatchAllCode loads all nodes and source blobs for files belonging to langs in
// two SQL queries total (one for nodes, one for blobs) instead of 2*N per-file
// queries. A file is included when it has a File node whose language is in
// langs and whose file_path is non-empty, matching DistinctFilePaths +
// NodesByFilePath + BlobsByFilePath semantics.
func (s *sqliteStore) BatchAllCode(langs []string) (map[string][]types.Node, map[string]map[string][]byte, error) {
	nodesByFile := make(map[string][]types.Node)
	blobsByFile := make(map[string]map[string][]byte)

	cleanLangs := make([]string, 0, len(langs))
	seenLang := make(map[string]bool, len(langs))
	for _, l := range langs {
		if l == "" || seenLang[l] {
			continue
		}
		seenLang[l] = true
		cleanLangs = append(cleanLangs, l)
	}
	if len(cleanLangs) == 0 {
		return nodesByFile, blobsByFile, nil
	}

	ph := placeholders(len(cleanLangs))
	args := anys(cleanLangs)

	nodeQuery := `SELECT ` + nodeColumns + `
		FROM nodes
		WHERE file_path IN (
			SELECT DISTINCT file_path FROM nodes
			WHERE language IN (` + ph + `) AND type = 'File' AND file_path != ''
		)
		ORDER BY file_path, start_line, rowid`

	nodeStmt, err := s.prepareCached(nodeQuery)
	if err != nil {
		return nil, nil, fmt.Errorf("batch all code prepare nodes: %w", err)
	}
	nodeRows, err := nodeStmt.Query(args...)
	if err != nil {
		return nil, nil, fmt.Errorf("batch all code query nodes: %w", err)
	}
	nodes, scanErr := scanNodes(nodeRows)
	_ = nodeRows.Close()
	if scanErr != nil {
		return nil, nil, fmt.Errorf("batch all code scan nodes: %w", scanErr)
	}
	for _, n := range nodes {
		nodesByFile[n.FilePath] = append(nodesByFile[n.FilePath], n)
	}

	blobQuery := `SELECT n.file_path, b.node_id, b.source
		FROM blobs b
		JOIN nodes n ON n.id = b.node_id
		WHERE n.file_path IN (
			SELECT DISTINCT file_path FROM nodes
			WHERE language IN (` + ph + `) AND type = 'File' AND file_path != ''
		)`

	blobStmt, err := s.prepareCached(blobQuery)
	if err != nil {
		return nil, nil, fmt.Errorf("batch all code prepare blobs: %w", err)
	}
	blobRows, err := blobStmt.Query(args...)
	if err != nil {
		return nil, nil, fmt.Errorf("batch all code query blobs: %w", err)
	}
	defer func() { _ = blobRows.Close() }()
	for blobRows.Next() {
		var fp, nodeID string
		var src []byte
		if err := blobRows.Scan(&fp, &nodeID, &src); err != nil {
			return nil, nil, fmt.Errorf("batch all code scan blob: %w", err)
		}
		if blobsByFile[fp] == nil {
			blobsByFile[fp] = make(map[string][]byte)
		}
		blobsByFile[fp][nodeID] = src
	}
	if err := blobRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("batch all code iterate blobs: %w", err)
	}

	for fp := range nodesByFile {
		if blobsByFile[fp] == nil {
			blobsByFile[fp] = make(map[string][]byte)
		}
	}
	return nodesByFile, blobsByFile, nil
}

// getBlobCached fetches a single node blob using the prepared statement cache.
func (s *sqliteStore) getBlobCached(id string) ([]byte, error) {
	stmt, err := s.prepareCached(`SELECT source FROM blobs WHERE node_id = ?`)
	if err != nil {
		return nil, err
	}
	var b []byte
	if err := stmt.QueryRow(id).Scan(&b); err != nil {
		return nil, err
	}
	return b, nil
}

// getNodeCached fetches a single node by ID using the prepared statement cache.
func (s *sqliteStore) getNodeCached(id string) (types.Node, error) {
	stmt, err := s.prepareCached(`SELECT ` + nodeColumns + ` FROM nodes WHERE id = ?`)
	if err != nil {
		return types.Node{}, err
	}
	return scanNode(stmt.QueryRow(id))
}
