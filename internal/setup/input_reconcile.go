package setup

import (
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/sourcepath"
	_ "modernc.org/sqlite"
)

// VerifyEngineInputs checks that every CKG-discovered file and every CKV
// in-tree code/document citation came from the retained source inventory.
// The candidate engines run exclusively on the staged copy; this independent
// comparison prevents a parser/discovery path from escaping that inventory.
// External reviewed corpora carry their own input digest and are not selected
// by the committed-source query below.
func VerifyEngineInputs(versionDir string, captured CapturedSource) error {
	if IsV2VersionDir(versionDir) {
		return VerifyV2EngineInputs(versionDir, captured)
	}
	if captured.Identity.SourceMode == "" {
		return fmt.Errorf("engine input reconciliation requires pinned source mode")
	}
	files := make(map[string]string, len(captured.Files))
	origins := make(map[string]string, len(captured.Files))
	for _, f := range captured.Files {
		origins[f.OriginID+"/"+f.Path] = f.SHA256
		if f.OriginID == "repo" {
			files[f.Path] = f.SHA256
		}
	}
	var graph struct {
		Files []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	if err := readJSON(filepath.Join(versionDir, "graph", "manifest.json"), &graph); err != nil {
		return fmt.Errorf("reconcile graph inputs: %w", err)
	}
	for _, f := range graph.Files {
		if files[f.Path] != f.SHA256 || f.SHA256 == "" {
			return fmt.Errorf("reconcile graph input %q differs from retained source", f.Path)
		}
	}
	var vector struct {
		InputFiles []struct {
			OriginID string `json:"origin_id"`
			Path     string `json:"path"`
			SHA256   string `json:"sha256"`
		} `json:"input_files"`
	}
	if err := readJSON(filepath.Join(versionDir, "vector", "manifest.json"), &vector); err != nil {
		return fmt.Errorf("reconcile vector manifest: %w", err)
	}
	vectorFiles := make(map[string]string, len(vector.InputFiles))
	for _, f := range vector.InputFiles {
		key := f.OriginID + "/" + f.Path
		if f.Path == "" || origins[key] == "" || origins[key] != f.SHA256 || vectorFiles[key] != "" {
			return fmt.Errorf("reconcile vector input %q differs from retained source", f.Path)
		}
		vectorFiles[key] = f.SHA256
	}
	dbPath := filepath.Join(versionDir, "vector", "vector.db")
	u := url.URL{Scheme: "file", Path: dbPath}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return fmt.Errorf("reconcile vector inputs: %w", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT DISTINCT file FROM chunks
		WHERE commit_hash = ? AND file NOT LIKE '@cks/%' AND chunk_kind IN ('symbol','function_split','file_header','doc')`,
		captured.Identity.SourceCommit)
	if err != nil {
		return fmt.Errorf("reconcile vector source files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return err
		}
		if path == "" || filepath.IsAbs(path) || filepath.ToSlash(filepath.Clean(path)) != path ||
			path == ".." || strings.HasPrefix(path, "../") || vectorFiles["repo/"+path] == "" {
			return fmt.Errorf("reconcile vector input %q is absent from retained source", path)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	external, err := db.Query(`SELECT DISTINCT file FROM chunks WHERE file LIKE '@cks/%'`)
	if err != nil {
		return err
	}
	defer func() { _ = external.Close() }()
	for external.Next() {
		var file string
		if err := external.Scan(&file); err != nil {
			return err
		}
		index, relative, reserved, valid := sourcepath.Parse(file)
		if !reserved || !valid || vectorFiles[sourcepath.Origin(index)+"/"+relative] == "" {
			return fmt.Errorf("uncaptured vector corpus input %q", file)
		}
	}
	return external.Err()
}
