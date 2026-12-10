package viewerapi

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

//go:embed all:web_assets
var viewerFS embed.FS

// EmbeddedAssets returns the active embedded viewer asset tree, preferring
// web_assets/app when built and falling back to web_assets root otherwise.
func EmbeddedAssets() (fs.FS, error) {
	root, err := fs.Sub(viewerFS, "web_assets")
	if err != nil {
		return nil, fmt.Errorf("viewerapi: missing embedded web_assets: %w", err)
	}
	return activeAssets(root)
}

func activeAssets(root fs.FS) (fs.FS, error) {
	info, err := fs.Stat(root, "app/index.html")
	if errors.Is(err, fs.ErrNotExist) {
		return root, nil
	}
	if err != nil {
		return nil, fmt.Errorf("viewerapi: inspect embedded payload: %w", err)
	}
	if info.IsDir() {
		return nil, errors.New("viewerapi: embedded app/index.html is a directory")
	}
	return fs.Sub(root, "app")
}

// CopyAssetsTo materializes the embedded viewer assets onto disk under dst.
func CopyAssetsTo(dst string) error {
	sub, err := EmbeddedAssets()
	if err != nil {
		return err
	}
	return fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := fs.ReadFile(sub, rel)
		if err != nil {
			return fmt.Errorf("viewerapi: read asset %s: %w", rel, err)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func serveStaticRoot(root *os.Root) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rel, ok := cleanStaticRelPath(r.URL.Path)
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		f, fi, status := openRootFile(root, rel)
		if status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		defer func() { _ = f.Close() }()

		http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
	})
}

func openRootFile(root *os.Root, rel string) (*os.File, fs.FileInfo, int) {
	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, http.StatusNotFound
		}
		return nil, nil, http.StatusForbidden
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, http.StatusForbidden
	}
	if fi.IsDir() {
		_ = f.Close()
		idx := path.Join(rel, "index.html")
		if rel == "." {
			idx = "index.html"
		}
		return openRootFile(root, idx)
	}
	return f, fi, http.StatusOK
}

func serveStaticFS(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rel, ok := cleanStaticRelPath(r.URL.Path)
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		data, name, modTime, status := readFSFile(fsys, rel)
		if status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		http.ServeContent(w, r, name, modTime, bytes.NewReader(data))
	})
}

func readFSFile(fsys fs.FS, rel string) ([]byte, string, time.Time, int) {
	fi, err := fs.Stat(fsys, rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", time.Time{}, http.StatusNotFound
		}
		return nil, "", time.Time{}, http.StatusForbidden
	}
	if fi.IsDir() {
		idx := path.Join(rel, "index.html")
		if rel == "." {
			idx = "index.html"
		}
		return readFSFile(fsys, idx)
	}
	f, err := fsys.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", time.Time{}, http.StatusNotFound
		}
		return nil, "", time.Time{}, http.StatusForbidden
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, "", time.Time{}, http.StatusInternalServerError
	}
	return data, fi.Name(), fi.ModTime(), http.StatusOK
}

func cleanStaticRelPath(urlPath string) (string, bool) {
	if hasTraversalSegment(urlPath) {
		return "", false
	}
	cleaned := path.Clean("/" + urlPath)
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" {
		return "index.html", true
	}
	return rel, true
}
