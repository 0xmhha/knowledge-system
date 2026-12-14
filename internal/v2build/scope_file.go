package v2build

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/safefs"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/system/testpath"
)

type scopeFilePayload struct {
	Include []string `json:"include"`
	Files   []struct {
		Path       string `json:"path"`
		IncludedBy string `json:"included_by,omitempty"`
	} `json:"files"`
}

func loadScopeFileAllowlist(scopePath string) ([]string, map[string]struct{}, error) {
	absScope, err := filepath.Abs(strings.TrimSpace(scopePath))
	if err != nil {
		return nil, nil, fmt.Errorf("resolve scope-file %q: %w", scopePath, err)
	}
	raw, err := safefs.ReadRegularFileBounded(absScope, safefs.DefaultMaxSourceFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read scope-file %q: %w", scopePath, err)
	}
	var payload scopeFilePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, nil, fmt.Errorf("parse scope-file %q: %w", scopePath, err)
	}

	rawPaths := make([]string, 0, len(payload.Include)+len(payload.Files))
	rawPaths = append(rawPaths, payload.Include...)
	for _, f := range payload.Files {
		rawPaths = append(rawPaths, f.Path)
	}

	allowedSet := make(map[string]struct{}, len(rawPaths))
	ordered := make([]string, 0, len(rawPaths))
	for _, p := range rawPaths {
		norm, err := normalizeSafeScopeRelPath(p)
		if err != nil {
			return nil, nil, fmt.Errorf("scope-file %q: %w", scopePath, err)
		}
		if _, dup := allowedSet[norm]; !dup {
			allowedSet[norm] = struct{}{}
			ordered = append(ordered, norm)
		}
	}
	if len(allowedSet) == 0 {
		return nil, nil, fmt.Errorf("scope-file %q contains no included files", scopePath)
	}
	return ordered, allowedSet, nil
}

func normalizeSafeScopeRelPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("invalid scoped path %q: %w", raw, safefs.ErrPathEscape)
	}
	if strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
		return "", fmt.Errorf("absolute scoped path %q refused: %w", raw, safefs.ErrPathEscape)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", fmt.Errorf("traversal in scoped path %q: %w", raw, safefs.ErrPathEscape)
		}
	}
	clean := filepath.ToSlash(filepath.Clean(raw))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("escaped scoped path %q: %w", raw, safefs.ErrPathEscape)
	}
	return clean, nil
}

func applyScopeFileFilter(reg *spi.Registry, absSrc string, scope spi.BuildScope, opts Options) (spi.BuildScope, scopeSkipReport, error) {
	ordered, allowedSet, err := loadScopeFileAllowlist(opts.ScopeFile)
	if err != nil {
		return spi.BuildScope{}, scopeSkipReport{}, err
	}
	if strings.TrimSpace(scope.Root) == "" {
		scope.Root = absSrc
	}

	langFilter := buildLangFilter(opts.Languages)
	goModPath := readGoModModulePathUnderRoot(absSrc, "go.mod")

	filtered := make([]spi.ScopedFile, 0, len(scope.Files))
	present := make(map[string]bool, len(scope.Files))
	for _, sf := range scope.Files {
		norm := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(sf.Path), "./"))
		if _, ok := allowedSet[norm]; !ok {
			continue
		}
		if opts.SkipTests && (sf.Layer == model.LayerTest || testpath.IsTest(norm)) {
			continue
		}
		if langFilter != nil && sf.Language != "" && !langFilter[strings.ToLower(sf.Language)] {
			continue
		}
		sf.Path = norm
		filtered = append(filtered, sf)
		present[norm] = true
	}

	var rep scopeSkipReport
	for _, rel := range ordered {
		if present[rel] {
			continue
		}
		if opts.SkipTests && testpath.IsTest(rel) {
			continue
		}
		fe, ok := reg.FrontendForPath(rel)
		if !ok {
			continue
		}
		lang := fe.Language()
		if langFilter != nil && !langFilter[strings.ToLower(lang)] {
			continue
		}
		if _, statErr := safefs.StatRegularFileUnderRoot(absSrc, rel, safefs.DefaultMaxSourceFileBytes); statErr != nil {
			if isPermissionError(statErr) {
				rep.recordUnreadable(rel, statErr)
				continue
			}
			if errors.Is(statErr, safefs.ErrSymlinkOrNonRegular) || errors.Is(statErr, safefs.ErrPathEscape) || errors.Is(statErr, safefs.ErrFileTooLarge) {
				slog.Warn("v2build: skipped unsafe or oversized file from scope-file", "path", rel, "error", statErr)
				rep.recordSkipped(rel, statErr)
				continue
			}
			if errors.Is(statErr, fs.ErrNotExist) {
				return spi.BuildScope{}, rep, fmt.Errorf("scope-file %q references missing file %q: %w", opts.ScopeFile, rel, statErr)
			}
			return spi.BuildScope{}, rep, fmt.Errorf("scope-file %q stat %q: %w", opts.ScopeFile, rel, statErr)
		}
		layer := model.LayerProduction
		if testpath.IsTest(rel) {
			layer = model.LayerTest
		}
		filtered = append(filtered, spi.ScopedFile{
			Path:     rel,
			AbsPath:  filepath.Join(absSrc, filepath.FromSlash(rel)),
			Language: lang,
			Package:  inferWalkPackage(absSrc, lang, rel, goModPath),
			Layer:    layer,
		})
		present[rel] = true
	}

	scope.Files = filtered
	if len(scope.Inclusions) > 0 {
		incs := make([]spi.ExplicitInclude, 0, len(scope.Inclusions))
		for _, inc := range scope.Inclusions {
			norm := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(inc.Path), "./"))
			if _, ok := allowedSet[norm]; ok {
				incs = append(incs, inc)
			}
		}
		scope.Inclusions = incs
	}

	var filterRep scopeSkipReport
	scope, filterRep = filterUnsafeScopedFilesWithReport(scope)
	rep.merge(filterRep)
	sort.Slice(scope.Files, func(i, j int) bool {
		return scope.Files[i].Path < scope.Files[j].Path
	})
	return scope, rep, nil
}
