package execguard

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	envPath    = "PATH"
	envPathExt = "PATHEXT"

	// windowsDefaultPathExt is the extension list os/exec uses when PATHEXT
	// is unset.
	windowsDefaultPathExt = ".com;.exe;.bat;.cmd"

	// anyExecBit matches the owner, group or other execute permission.
	anyExecBit = 0o111
)

// ErrToolUnavailable reports that a tool has no usable binary outside the
// untrusted repository.
var ErrToolUnavailable = errors.New("execguard: tool unavailable")

// ErrToolInRepository reports that a tool resolves to a binary inside the
// untrusted repository. Every error that wraps it also wraps
// ErrToolUnavailable, so callers that only need "can I run it" test for
// ErrToolUnavailable.
var ErrToolInRepository = errors.New("execguard: tool resolves inside the repository")

// RepoGuard decides whether paths lie inside untrusted repository roots. It
// compares the lexical, symlink-resolved (including non-existent suffixes under
// symlinked parents), case-normalized (on darwin/windows), and inode-matched
// (os.SameFile across existing ancestors) forms of both the path and each
// root, so neither a symlinked root, a symlink into a root, nor a
// case-variant path alias escapes the check. The zero value guards no
// directory; its SanitizePath still drops empty and relative entries.
type RepoGuard struct {
	roots []guardedRoot
}

type guardedRoot struct {
	path string
	info os.FileInfo
}

// NewRepoGuard returns a guard for repoRoot and for every non-empty root in
// more, such as the source repository a working copy was made from. A
// relative root is taken relative to the current directory, and an empty
// repoRoot means the current directory, which is where a child started
// without a directory runs.
func NewRepoGuard(repoRoot string, more ...string) RepoGuard {
	roots := guardRoots(repoRoot)
	for _, root := range more {
		if root != "" {
			roots = append(roots, guardRoots(root)...)
		}
	}
	return RepoGuard{roots: roots}
}

// guardRoots returns the absolute form of root and, when it differs, its
// symlink-resolved form (resolving existing parent symlinks even when the leaf
// path does not yet exist).
func guardRoots(root string) []guardedRoot {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = filepath.Clean(root)
	}
	absInfo, _ := os.Stat(abs)
	roots := []guardedRoot{{path: abs, info: absInfo}}
	if real, err := resolvePathWithSymlinks(abs, 0); err == nil && real != abs {
		realInfo, _ := os.Stat(real)
		roots = append(roots, guardedRoot{path: real, info: realInfo})
	}
	return roots
}

// Contains reports whether path is one of the guarded roots or lies under one.
// A relative path is taken relative to the current directory.
func (g RepoGuard) Contains(path string) bool {
	if len(g.roots) == 0 {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	candidates := []string{abs}
	if real, err := resolvePathWithSymlinks(abs, 0); err == nil && real != abs {
		candidates = append(candidates, real)
	}
	for _, root := range g.roots {
		for _, cand := range candidates {
			if isWithin(cand, root.path) {
				return true
			}
		}
	}
	for _, cand := range candidates {
		if g.hasSameFileAncestor(cand) {
			return true
		}
	}
	return false
}

// hasSameFileAncestor walks existing ancestors of path and checks os.SameFile
// against each guarded root's stat info so case-insensitive filesystems (on
// any OS) and directory aliases cannot bypass lexical containment.
func (g RepoGuard) hasSameFileAncestor(path string) bool {
	cur := filepath.Clean(path)
	for {
		if info, err := os.Stat(cur); err == nil {
			for _, root := range g.roots {
				if root.info != nil && os.SameFile(info, root.info) {
					return true
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// SanitizePath returns pathList without its empty, relative and
// in-repository entries, in their original order. A child runs in the
// repository, so an empty or relative entry such as "." resolves there; a
// tool given the result cannot re-resolve a program the repository ships,
// whether it runs one itself (cargo running rustc) or through a #! line
// such as "/usr/bin/env node".
func (g RepoGuard) SanitizePath(pathList string) string {
	var kept []string
	for _, entry := range filepath.SplitList(pathList) {
		if g.trustedPathEntry(entry) {
			kept = append(kept, entry)
		}
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

// ResolveTool returns the absolute path of the binary to run for name. A
// bare name is looked up in this process's PATH after SanitizePath, so a
// binary inside the repository is skipped and a copy outside it, if any,
// is used. A name with a directory component is used as given, after it is
// made absolute. Either way the result is refused when it, or the file a
// symlink at it points to, lies inside the repository.
//
// The returned error wraps ErrToolUnavailable, and also ErrToolInRepository
// when a binary for name exists only inside the repository.
func (g RepoGuard) ResolveTool(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("%w: empty tool name", ErrToolUnavailable)
	}
	if strings.ContainsAny(name, pathSeparators()) {
		return g.resolveExplicit(name)
	}
	shadowed := ""
	for _, entry := range filepath.SplitList(os.Getenv(envPath)) {
		trusted := g.trustedPathEntry(entry)
		if !trusted && !filepath.IsAbs(entry) {
			continue
		}
		for _, cand := range executableCandidates(filepath.Join(entry, name)) {
			if !isExecutableFile(cand) {
				continue
			}
			if !trusted || g.Contains(cand) {
				if shadowed == "" {
					shadowed = cand
				}
				continue
			}
			return cand, nil
		}
	}
	if shadowed != "" {
		return "", fmt.Errorf("%w: %w: %s is %s", ErrToolUnavailable, ErrToolInRepository, name, shadowed)
	}
	return "", fmt.Errorf("%w: %s not found on PATH outside the repository", ErrToolUnavailable, name)
}

// CheckInherited reports an error wrapping ErrToolInRepository when name,
// resolved the way os/exec resolves a bare name (against this process's
// PATH, which neither Options nor SanitizePath change), is a binary inside
// the repository. It is for libraries that start a tool by name
// themselves, such as go/packages running "go", where ResolveTool's result
// cannot be passed in. It returns nil when os/exec finds nothing; the
// library reports that itself.
func (g RepoGuard) CheckInherited(name string) error {
	resolved, err := exec.LookPath(name)
	if err != nil {
		return nil
	}
	if g.Contains(resolved) {
		return fmt.Errorf("%w: %w: %s is %s", ErrToolUnavailable, ErrToolInRepository, name, resolved)
	}
	return nil
}

// ResolveTool is NewRepoGuard(repoRoot).ResolveTool(name): the binary to
// run for name in a command against the untrusted repository at repoRoot.
func ResolveTool(name, repoRoot string) (string, error) {
	return NewRepoGuard(repoRoot).ResolveTool(name)
}

// SanitizedPath returns this process's PATH without the empty, relative
// and in-repository entries a child running in repoRoot could resolve a
// repository program through. Runner.Run applies it to the child's PATH
// when Options.RepoRoot is set.
func SanitizedPath(repoRoot string) string {
	return NewRepoGuard(repoRoot).SanitizePath(os.Getenv(envPath))
}

func (g RepoGuard) trustedPathEntry(entry string) bool {
	return entry != "" && filepath.IsAbs(entry) && !g.Contains(entry)
}

func (g RepoGuard) resolveExplicit(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrToolUnavailable, name, err)
	}
	for _, cand := range executableCandidates(abs) {
		if !isExecutableFile(cand) {
			continue
		}
		if g.Contains(cand) {
			return "", fmt.Errorf("%w: %w: %s", ErrToolUnavailable, ErrToolInRepository, cand)
		}
		return cand, nil
	}
	return "", fmt.Errorf("%w: %s is not an executable file", ErrToolUnavailable, abs)
}

func isWithin(path, root string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		path = strings.ToLower(path)
		root = strings.ToLower(root)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func pathSeparators() string {
	if runtime.GOOS == "windows" {
		return `\/`
	}
	return "/"
}

// executableCandidates lists the files os/exec would try for path: path
// itself, and on Windows path with each PATHEXT extension.
func executableCandidates(path string) []string {
	if runtime.GOOS != "windows" {
		return []string{path}
	}
	exts := os.Getenv(envPathExt)
	if exts == "" {
		exts = windowsDefaultPathExt
	}
	var out []string
	if filepath.Ext(path) != "" {
		out = append(out, path)
	}
	for _, ext := range strings.Split(strings.ToLower(exts), ";") {
		if ext != "" {
			out = append(out, path+ext)
		}
	}
	return out
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&anyExecBit != 0
}
