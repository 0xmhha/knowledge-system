// Package scope implements the 2-phase Hexagonal BuildScope resolver and
// reachable-file policy filters (Phase 0A manifest discovery + Phase 0B
// reachability/archive filtering and deterministic ScopeDigest).
package scope

import (
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/spi"
)

var ignoredDirSegments = map[string]struct{}{
	".git":         {},
	".hg":          {},
	".svn":         {},
	".ckg":         {},
	".cks":         {},
	"vendor":       {},
	"node_modules": {},
	".next":        {},
	"dist":         {},
	".venv":        {},
	"__pycache__":  {},
	".cache":       {},
	".tox":         {},
	"target":       {},
	"archive":      {},
	"testdata":     {},
}

var systemArchivePrefixes = []string{
	"system/eval",
	"system/archive",
	"system/benchmarks",
	"system/testdata",
}

// IsArchiveOrIgnoredPath reports whether a slash-normalized path relative to the
// workspace root belongs to VCS metadata, dependency/build caches, unreferenced
// archive/testdata fixtures, or past evaluation archive directories under system/.
//
// Callers MUST pass a path relative to the workspace root (never an absolute
// filesystem path), so genuine production packages named "system" in external
// repositories are preserved unless located under system/{eval,archive,benchmarks,testdata}.
func IsArchiveOrIgnoredPath(relSlashPath string) bool {
	norm := normalizeRelSlash(relSlashPath)
	if norm == "" || norm == "." {
		return false
	}

	for _, seg := range strings.Split(norm, "/") {
		if _, blocked := ignoredDirSegments[seg]; blocked {
			return true
		}
	}

	for _, prefix := range systemArchivePrefixes {
		if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
			return true
		}
	}
	return false
}

// DefaultArchiveExclusions returns the default spi.ScopePolicy that excludes
// VCS/dependency/build directories, archive/**, testdata/**, and past
// evaluation archive snapshots under system/.
func DefaultArchiveExclusions() spi.ScopePolicy {
	return spi.ScopePolicyFunc(func(scope spi.BuildScope) spi.BuildScope {
		if len(scope.Files) > 0 {
			filtered := make([]spi.ScopedFile, 0, len(scope.Files))
			for _, f := range scope.Files {
				if !IsArchiveOrIgnoredPath(f.Path) {
					filtered = append(filtered, f)
				}
			}
			scope.Files = filtered
		}
		if len(scope.Inclusions) > 0 {
			filteredInc := make([]spi.ExplicitInclude, 0, len(scope.Inclusions))
			for _, inc := range scope.Inclusions {
				if !IsArchiveOrIgnoredPath(inc.Path) {
					filteredInc = append(filteredInc, inc)
				}
			}
			scope.Inclusions = filteredInc
		}
		return scope
	})
}

func normalizeRelSlash(raw string) string {
	norm := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	norm = strings.TrimPrefix(norm, "/")
	norm = strings.TrimSuffix(norm, "/")
	return norm
}
