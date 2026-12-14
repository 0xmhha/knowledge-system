package setup

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/sourcepath"
	"golang.org/x/sys/unix"
)

// MaterializeRetainedReadTree makes a private, disposable plain source tree
// for retrieval. It has no Git metadata: history remains in the graph index,
// while citation checks and body fetches use exactly the archived bytes.
// The returned cleanup must be called when the server exits.
func MaterializeRetainedReadTree(versionDir string) (string, func(), error) {
	return MaterializeRetainedReadTreeContext(context.Background(), versionDir)
}

// MaterializeRetainedReadTreeContext is MaterializeRetainedReadTree within a
// request; it reuses a RequestVerification carried by ctx for the same version.
func MaterializeRetainedReadTreeContext(ctx context.Context, versionDir string) (string, func(), error) {
	root, _, cleanup, err := MaterializeRetainedReadTreeGuardedContext(ctx, versionDir)
	return root, cleanup, err
}

// MaterializeRetainedReadTreeGuardedContext materializes a private plain source
// tree and returns ctx fortified with retained source/origin/materialized roots.
func MaterializeRetainedReadTreeGuardedContext(ctx context.Context, versionDir string) (string, context.Context, func(), error) {
	ctx = execguard.WithUntrustedRoots(ctx, retainedVersionSrcRoots(versionDir)...)
	identity, err := InspectVersionIdentityContext(ctx, versionDir)
	if err != nil {
		return "", ctx, nil, err
	}
	if identity == nil {
		return "", ctx, nil, fmt.Errorf("reindex_required: no pinned source archive")
	}
	sources := filepath.Join(versionDir, "sources")
	if info, err := os.Lstat(filepath.Join(sources, "manifest.json")); err != nil || !info.Mode().IsRegular() {
		return "", ctx, nil, fmt.Errorf("source_missing: retained source manifest is unavailable")
	}
	var captured CapturedSource
	if err := readJSON(filepath.Join(sources, "manifest.json"), &captured); err != nil || captured.Identity != identity.Source {
		return "", ctx, nil, fmt.Errorf("snapshot_mismatch: retained source manifest differs from dataset")
	}
	ctx = captured.withUntrustedRoots(ctx)
	captured.BlobDir = filepath.Join(sources, "blobs")
	// A server killed during cleanup leaves its plain source copy behind.
	// Name each copy after its owner and remove copies of exited owners.
	sweepStaleReadTrees(os.TempDir())
	root, err := os.MkdirTemp("", fmt.Sprintf("%s%d-", readTreePrefix, os.Getpid()))
	if err != nil {
		return "", ctx, nil, err
	}
	ctx = execguard.WithUntrustedRoots(ctx, root)
	cleanup := func() { _ = os.RemoveAll(root) }
	for _, file := range captured.Files {
		relative := file.Path
		if file.OriginID != "repo" {
			if !strings.HasPrefix(file.OriginID, "docs:corpus.") {
				continue
			}
			index, err := strconv.Atoi(strings.TrimPrefix(file.OriginID, "docs:corpus."))
			if err != nil || index < 0 || sourcepath.Origin(index) != file.OriginID {
				cleanup()
				return "", ctx, nil, fmt.Errorf("invalid retained docs origin")
			}
			relative = sourcepath.Docs(index, file.Path)
		}
		buf, err := captured.ReadBlob(file.SHA256)
		if err != nil || int64(len(buf)) != file.Size {
			cleanup()
			if err == nil {
				err = fmt.Errorf("snapshot_mismatch: retained source size changed")
			}
			return "", ctx, nil, err
		}
		if err := writeMaterializedFile(filepath.Join(root, filepath.FromSlash(relative)), buf, 0o600); err != nil {
			cleanup()
			return "", ctx, nil, err
		}
	}
	return root, ctx, cleanup, nil
}

func retainedVersionSrcRoots(versionDir string) []string {
	if versionDir == "" {
		return nil
	}
	var roots []string
	for _, p := range []string{filepath.Join(versionDir, V2ManifestFilename), filepath.Join(versionDir, "graph", "manifest.json"), filepath.Join(versionDir, "vector", "manifest.json")} {
		var m graphManifest
		if readJSON(p, &m) == nil && m.SrcRoot != "" {
			roots = append(roots, m.SrcRoot)
		}
	}
	var src struct {
		Root            string            `json:"root"`
		OriginRoots     map[string]string `json:"origin_roots"`
		ExternalOrigins []CaptureOrigin   `json:"external_origins"`
	}
	if readJSON(filepath.Join(versionDir, "sources", "manifest.json"), &src) == nil {
		if src.Root != "" {
			roots = append(roots, src.Root)
		}
		roots = appendSortedMapValues(roots, src.OriginRoots)
		roots = append(roots, originRoots(src.ExternalOrigins)...)
	}
	return roots
}

func appendSortedMapValues(dst []string, m map[string]string) []string {
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if v := m[k]; v != "" {
			dst = append(dst, v)
		}
	}
	return dst
}

func writeMaterializedFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, mode)
}

const readTreePrefix = "cks-read-source-"

// sweepStaleReadTrees removes retained read trees under dir whose owning
// process has exited. Only names of the form cks-read-source-<pid>-<random>
// are considered; a live or unknown owner, a reused PID, an unparsable name
// or a non-directory is left alone. Failures are ignored: the sweep is a
// best-effort cleanup that must not block serving.
func sweepStaleReadTrees(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), readTreePrefix)
		if !ok || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		owner, _, ok := strings.Cut(rest, "-")
		pid, err := strconv.Atoi(owner)
		if !ok || err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		if unix.Kill(pid, 0) != unix.ESRCH {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
	}
}
