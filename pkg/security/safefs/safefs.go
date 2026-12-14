package safefs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// DefaultMaxSourceFileBytes caps single-file reads across scope extractors,
// graph builders, and markdown document ingestion at 16 MiB. This prevents OOM
// on giant artifacts and stays well below the uint32 line-offset limit.
const DefaultMaxSourceFileBytes int64 = 16 << 20

var (
	// ErrSymlinkOrNonRegular indicates a target file or intermediate path
	// component is a symbolic link or non-regular file (directory, FIFO, socket,
	// device), or changed identity across open.
	ErrSymlinkOrNonRegular = errors.New("safefs: symlink or non-regular file refused")

	// ErrFileTooLarge indicates a file exceeds the configured maximum byte cap.
	ErrFileTooLarge = errors.New("safefs: file exceeds maximum allowed size")

	// ErrPathEscape indicates a path is empty, invalid, or escapes the root directory.
	ErrPathEscape = errors.New("safefs: path escapes root directory")
)

// IsRegularDirEntry reports whether d is a non-nil regular-file directory entry.
// Symbolic links, directories, FIFOs, sockets, and devices all return false.
func IsRegularDirEntry(d fs.DirEntry) bool {
	return d != nil && d.Type().IsRegular()
}

// IsSymlinkDirEntry reports whether d is a non-nil symbolic link entry.
func IsSymlinkDirEntry(d fs.DirEntry) bool {
	return d != nil && d.Type()&fs.ModeSymlink != 0
}

// CheckRegularDirUnderRoot verifies that relOrAbsPath resolves strictly inside
// rootDir and that every path component up to and including the target is a
// real directory (no symbolic links).
func CheckRegularDirUnderRoot(rootDir, relOrAbsPath string) error {
	resolvedRoot, relFS, err := resolveRelUnderRoot(rootDir, relOrAbsPath)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return fmt.Errorf("safefs: open root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	parts := strings.Split(relFS, "/")
	for i := range parts {
		if parts[i] == "" || parts[i] == "." || parts[i] == ".." {
			return fmt.Errorf("safefs: invalid path component in %q: %w", relFS, ErrPathEscape)
		}
		prefix := filepath.FromSlash(strings.Join(parts[:i+1], "/"))
		info, lerr := root.Lstat(prefix)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				return fmt.Errorf("safefs: stat %q: %w", relFS, lerr)
			}
			return fmt.Errorf("safefs: lstat %q: %w", prefix, lerr)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("safefs: refused non-directory or symlink component %q in %q: %w", parts[i], relFS, ErrSymlinkOrNonRegular)
		}
	}
	return nil
}

// StatRegularFileUnderRoot validates that relOrAbsPath resolves strictly inside
// rootDir to a regular, non-symlink file no larger than maxBytes, returning its
// FileInfo without reading its content. If maxBytes <= 0,
// DefaultMaxSourceFileBytes is used.
func StatRegularFileUnderRoot(rootDir, relOrAbsPath string, maxBytes int64) (fs.FileInfo, error) {
	f, info, _, err := openRegularFileUnderRoot(rootDir, relOrAbsPath, maxBytes)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return info, nil
}

// ReadRegularFileUnderRoot reads relOrAbsPath strictly confined beneath
// rootDir, refusing any symlink (intermediate or final), non-regular file, root
// traversal escape, or file exceeding maxBytes. If maxBytes <= 0,
// DefaultMaxSourceFileBytes is used.
//
// Symlinks on rootDir itself (such as macOS /var -> /private/var) are resolved
// before confinement, whereas symlinks at or below rootDir are never followed.
func ReadRegularFileUnderRoot(rootDir, relOrAbsPath string, maxBytes int64) ([]byte, error) {
	limit := effectiveMaxBytes(maxBytes)
	f, _, relFS, err := openRegularFileUnderRoot(rootDir, relOrAbsPath, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBounded(f, relFS, limit)
}

func openRegularFileUnderRoot(rootDir, relOrAbsPath string, maxBytes int64) (*os.File, fs.FileInfo, string, error) {
	limit := effectiveMaxBytes(maxBytes)

	resolvedRoot, relFS, err := resolveRelUnderRoot(rootDir, relOrAbsPath)
	if err != nil {
		return nil, nil, "", err
	}

	root, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return nil, nil, "", fmt.Errorf("safefs: open root %q: %w", rootDir, err)
	}
	defer func() { _ = root.Close() }()

	parts := strings.Split(relFS, "/")
	var finalInfo fs.FileInfo
	for i := range parts {
		if parts[i] == "" || parts[i] == "." || parts[i] == ".." {
			return nil, nil, "", fmt.Errorf("safefs: invalid path component in %q: %w", relFS, ErrPathEscape)
		}
		prefix := filepath.FromSlash(strings.Join(parts[:i+1], "/"))
		info, lerr := root.Lstat(prefix)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				return nil, nil, "", fmt.Errorf("safefs: stat %q: %w", relFS, lerr)
			}
			return nil, nil, "", fmt.Errorf("safefs: lstat %q: %w", prefix, lerr)
		}
		if i < len(parts)-1 {
			if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
				return nil, nil, "", fmt.Errorf("safefs: refused non-directory or symlink component %q in %q: %w", parts[i], relFS, ErrSymlinkOrNonRegular)
			}
			continue
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, nil, "", fmt.Errorf("safefs: refused symlink or non-regular file %q: %w", relFS, ErrSymlinkOrNonRegular)
		}
		finalInfo = info
	}

	if finalInfo.Size() > limit {
		return nil, nil, "", fmt.Errorf("safefs: file %q size %d exceeds limit %d: %w", relFS, finalInfo.Size(), limit, ErrFileTooLarge)
	}

	relNative := filepath.FromSlash(relFS)
	f, err := root.Open(relNative)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			if post, lerr := root.Lstat(relNative); lerr == nil && (post.Mode()&fs.ModeSymlink != 0 || !post.Mode().IsRegular()) {
				return nil, nil, "", fmt.Errorf("safefs: refused symlink or non-regular file %q: %w", relFS, ErrSymlinkOrNonRegular)
			}
		}
		return nil, nil, "", fmt.Errorf("safefs: open %q: %w", relFS, err)
	}

	openedInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, "", fmt.Errorf("safefs: stat opened file %q: %w", relFS, err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(finalInfo, openedInfo) {
		_ = f.Close()
		return nil, nil, "", fmt.Errorf("safefs: file %q changed or became non-regular during open: %w", relFS, ErrSymlinkOrNonRegular)
	}
	for i := 0; i < len(parts)-1; i++ {
		prefix := filepath.FromSlash(strings.Join(parts[:i+1], "/"))
		if pinfo, lerr := root.Lstat(prefix); lerr != nil || pinfo.Mode()&fs.ModeSymlink != 0 || !pinfo.IsDir() {
			_ = f.Close()
			return nil, nil, "", fmt.Errorf("safefs: directory component %q changed during open: %w", parts[i], ErrSymlinkOrNonRegular)
		}
	}
	if openedInfo.Size() > limit {
		_ = f.Close()
		return nil, nil, "", fmt.Errorf("safefs: file %q size %d exceeds limit %d: %w", relFS, openedInfo.Size(), limit, ErrFileTooLarge)
	}

	return f, openedInfo, relFS, nil
}

// ReadRegularFileBounded reads absPath without following a symlink at absPath,
// refusing non-regular files and files exceeding maxBytes. It is intended ONLY
// as a fallback when no repository root directory is available; callers that
// have a root directory MUST prefer ReadRegularFileUnderRoot. If maxBytes <= 0,
// DefaultMaxSourceFileBytes is used.
func ReadRegularFileBounded(absPath string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(absPath) == "" || strings.ContainsRune(absPath, 0) {
		return nil, fmt.Errorf("safefs: invalid file path: %w", ErrPathEscape)
	}
	limit := effectiveMaxBytes(maxBytes)

	info, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("safefs: stat %q: %w", absPath, err)
		}
		return nil, fmt.Errorf("safefs: lstat %q: %w", absPath, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("safefs: refused symlink or non-regular file %q: %w", absPath, ErrSymlinkOrNonRegular)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("safefs: file %q size %d exceeds limit %d: %w", absPath, info.Size(), limit, ErrFileTooLarge)
	}

	f, err := openFileNoFollow(absPath)
	if err != nil {
		if isSymlinkOpenError(err) {
			return nil, fmt.Errorf("safefs: refused symlink %q: %w", absPath, ErrSymlinkOrNonRegular)
		}
		return nil, fmt.Errorf("safefs: open %q: %w", absPath, err)
	}
	defer func() { _ = f.Close() }()

	openedInfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("safefs: stat opened file %q: %w", absPath, err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("safefs: file %q changed or became non-regular during open: %w", absPath, ErrSymlinkOrNonRegular)
	}
	if openedInfo.Size() > limit {
		return nil, fmt.Errorf("safefs: file %q size %d exceeds limit %d: %w", absPath, openedInfo.Size(), limit, ErrFileTooLarge)
	}

	return readBounded(f, absPath, limit)
}

func readBounded(f *os.File, label string, limit int64) ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("safefs: read %q: %w", label, err)
	}
	if int64(len(buf)) > limit {
		return nil, fmt.Errorf("safefs: file %q exceeded read limit %d: %w", label, limit, ErrFileTooLarge)
	}
	return buf, nil
}

func effectiveMaxBytes(maxBytes int64) int64 {
	if maxBytes <= 0 {
		return DefaultMaxSourceFileBytes
	}
	return maxBytes
}

func resolveRelUnderRoot(rootDir, relOrAbsPath string) (string, string, error) {
	if strings.TrimSpace(rootDir) == "" || strings.TrimSpace(relOrAbsPath) == "" {
		return "", "", fmt.Errorf("safefs: empty root or target path: %w", ErrPathEscape)
	}
	if strings.ContainsRune(rootDir, 0) || strings.ContainsRune(relOrAbsPath, 0) {
		return "", "", fmt.Errorf("safefs: nul byte in path: %w", ErrPathEscape)
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", "", fmt.Errorf("safefs: resolve root %q: %w", rootDir, err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", fmt.Errorf("safefs: resolve root symlinks %q: %w", rootDir, err)
	}
	rootInfo, err := os.Stat(resolvedRoot)
	if err != nil {
		return "", "", fmt.Errorf("safefs: stat root %q: %w", rootDir, err)
	}
	if !rootInfo.IsDir() {
		return "", "", fmt.Errorf("safefs: root %q is not a directory: %w", rootDir, ErrPathEscape)
	}

	if hasDotDotSegment(relOrAbsPath) {
		return "", "", fmt.Errorf("safefs: traversal segment in %q: %w", relOrAbsPath, ErrPathEscape)
	}

	if !filepath.IsAbs(relOrAbsPath) {
		cleaned := filepath.ToSlash(filepath.Clean(relOrAbsPath))
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return "", "", fmt.Errorf("safefs: relative path %q escapes root: %w", relOrAbsPath, ErrPathEscape)
		}
		return resolvedRoot, cleaned, nil
	}

	absTarget := filepath.Clean(relOrAbsPath)
	if rel, ok := relWithin(absRoot, absTarget); ok {
		return resolvedRoot, rel, nil
	}
	if rel, ok := relWithin(resolvedRoot, absTarget); ok {
		return resolvedRoot, rel, nil
	}

	// Support OS-level root symlinks above rootDir (e.g. macOS /var -> /private/var)
	// without ever following symlinks below rootDir.
	cur := filepath.Dir(absTarget)
	for {
		ancInfo, lerr := os.Lstat(cur)
		if lerr == nil && ancInfo.IsDir() && os.SameFile(ancInfo, rootInfo) {
			if rel, ok := relWithin(cur, absTarget); ok {
				return resolvedRoot, rel, nil
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	return "", "", fmt.Errorf("safefs: path %q is outside root %q: %w", relOrAbsPath, rootDir, ErrPathEscape)
}

func hasDotDotSegment(p string) bool {
	slash := filepath.ToSlash(p)
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func relWithin(base, target string) (string, bool) {
	rel, err := filepath.Rel(base, target)
	if err != nil || filepath.IsAbs(rel) {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	if slash == "." || slash == ".." || strings.HasPrefix(slash, "../") {
		return "", false
	}
	return slash, true
}
