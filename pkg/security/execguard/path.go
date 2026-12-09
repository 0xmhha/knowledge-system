package execguard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const maxSymlinkDepth = 40

// ErrPathEscape is returned when a candidate path traverses or symlinks outside
// the allowed root directory.
var ErrPathEscape = errors.New("execguard: path escapes root")

// SafePathWithinRoot canonicalizes root and resolves candidate against it,
// verifying that the resulting real path stays strictly within root. It handles
// both existing and non-existing leaf paths, dangling symlinks, and rejects
// sibling-prefix escapes such as /data_secret matching /data.
func SafePathWithinRoot(root, candidate string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("%w: empty root", ErrPathEscape)
	}
	if strings.ContainsRune(root, '\x00') || strings.ContainsRune(candidate, '\x00') {
		return "", fmt.Errorf("%w: null byte in path", ErrPathEscape)
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("execguard: resolve root: %w", err)
	}
	realRoot, err := resolvePathWithSymlinks(absRoot, 0)
	if err != nil {
		return "", fmt.Errorf("execguard: canonicalize root: %w", err)
	}

	var target string
	if filepath.IsAbs(candidate) {
		target = filepath.Clean(candidate)
	} else {
		target = filepath.Join(realRoot, candidate)
	}

	realTarget, err := resolvePathWithSymlinks(target, 0)
	if err != nil {
		if errors.Is(err, ErrPathEscape) {
			return "", err
		}
		return "", fmt.Errorf("execguard: canonicalize target: %w", err)
	}

	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPathEscape, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: %s", ErrPathEscape, candidate)
	}

	return realTarget, nil
}

func resolvePathWithSymlinks(p string, depth int) (string, error) {
	if depth > maxSymlinkDepth {
		return "", fmt.Errorf("%w: too many symlink levels", ErrPathEscape)
	}

	cur := filepath.Clean(p)
	var tail []string

	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr == nil {
				return joinTail(resolved, tail), nil
			}
			if errors.Is(evalErr, fs.ErrNotExist) && fi.Mode()&os.ModeSymlink != 0 {
				linkTarget, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(linkTarget) {
					linkTarget = filepath.Join(filepath.Dir(cur), linkTarget)
				}
				resolvedLink, rerr := resolvePathWithSymlinks(linkTarget, depth+1)
				if rerr != nil {
					return "", rerr
				}
				return joinTail(resolvedLink, tail), nil
			}
			return "", evalErr
		}

		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return joinTail(cur, tail), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func joinTail(base string, reversedTail []string) string {
	out := base
	for i := len(reversedTail) - 1; i >= 0; i-- {
		out = filepath.Join(out, reversedTail[i])
	}
	return out
}
