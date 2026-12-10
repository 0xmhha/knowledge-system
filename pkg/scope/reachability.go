package scope

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
	"github.com/0xmhha/knowledge-system/pkg/system/testpath"
)

// FilterAndClassifyScope executes Phase 0B over a resolved BuildScope:
//   - normalizes slash paths and populates AbsPath,
//   - deduplicates ScopedFiles by normalized relative path,
//   - ensures every file has a valid Layer classification,
//   - drops LayerTest files when opts.SkipTests is true,
//   - applies spi.LinkedOnlyPolicy and DefaultArchiveExclusions when !opts.IncludeUnused,
//   - applies any caller-supplied opts.Policies,
//   - sorts slices deterministically and computes ScopeDigest.
func FilterAndClassifyScope(root string, scope spi.BuildScope, opts ResolveOptions) spi.BuildScope {
	if scope.Root == "" && root != "" {
		scope.Root = root
	}

	seen := make(map[string]spi.ScopedFile, len(scope.Files))
	for _, f := range scope.Files {
		rel := normalizeRelSlash(f.Path)
		if rel == "" && f.AbsPath != "" && scope.Root != "" {
			if r, err := filepath.Rel(scope.Root, f.AbsPath); err == nil {
				rel = normalizeRelSlash(r)
			}
		}
		if rel == "" || strings.HasPrefix(rel, "..") {
			continue
		}
		f.Path = rel
		if f.AbsPath == "" && scope.Root != "" {
			f.AbsPath = filepath.Join(scope.Root, filepath.FromSlash(rel))
		}
		if !f.Layer.Valid() {
			f.Layer = classifyLayer(rel)
		}
		if opts.SkipTests && f.Layer == model.LayerTest {
			continue
		}

		if existing, dup := seen[rel]; dup {
			seen[rel] = mergeScopedFile(existing, f)
			continue
		}
		seen[rel] = f
	}

	files := make([]spi.ScopedFile, 0, len(seen))
	for _, f := range seen {
		files = append(files, f)
	}
	scope.Files = files

	if !opts.IncludeUnused {
		scope = spi.LinkedOnlyPolicy.Filter(scope)
		scope = DefaultArchiveExclusions().Filter(scope)
	}
	for _, pol := range opts.Policies {
		if pol != nil {
			scope = pol.Filter(scope)
		}
	}

	sort.Slice(scope.Files, func(i, j int) bool {
		return scope.Files[i].Path < scope.Files[j].Path
	})
	scope.EntryPoints = dedupSortedStrings(scope.EntryPoints)
	scope.BuildTags = dedupSortedStrings(scope.BuildTags)
	scope.OutsideModules = dedupSortedModules(scope.OutsideModules)
	scope.Inclusions = dedupSortedInclusions(scope.Inclusions)

	scope.ScopeDigest = ComputeScopeDigest(scope)
	return scope
}

// ComputeScopeDigest returns a deterministic SHA-256 hex digest over the
// scope's build configuration, build tags, entry points, and sorted files.
func ComputeScopeDigest(s spi.BuildScope) string {
	sortedTags := dedupSortedStrings(s.BuildTags)
	tagList := strings.Join(sortedTags, ",")

	files := append([]spi.ScopedFile(nil), s.Files...)
	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%s|%s\n", s.BuildSystem, s.ConfigID, s.TargetTriple, s.ToolchainHash, tagList)
	for _, ep := range dedupSortedStrings(s.EntryPoints) {
		_, _ = fmt.Fprintf(h, "ep:%s\n", ep)
	}
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "f:%s|%s|%s|%s|%s|%s|%s\n", f.Path, f.Layer, f.Language, s.BuildSystem, tagList, f.Package, f.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func classifyLayer(relSlash string) model.Layer {
	if testpath.IsTest(relSlash) {
		return model.LayerTest
	}
	return model.LayerProduction
}

func mergeScopedFile(a, b spi.ScopedFile) spi.ScopedFile {
	if a.AbsPath == "" {
		a.AbsPath = b.AbsPath
	}
	if a.Language == "" {
		a.Language = b.Language
	}
	if a.Package == "" {
		a.Package = b.Package
	}
	if a.SHA256 == "" {
		a.SHA256 = b.SHA256
	}
	if len(a.CompileArgs) == 0 && len(b.CompileArgs) > 0 {
		a.CompileArgs = append([]string(nil), b.CompileArgs...)
	}
	if a.Layer == model.LayerOutside && b.Layer != model.LayerOutside && b.Layer.Valid() {
		a.Layer = b.Layer
	}
	return a
}

func dedupSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func dedupSortedModules(in []spi.ExternalModule) []spi.ExternalModule {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]spi.ExternalModule, len(in))
	for _, m := range in {
		if m.Name == "" {
			continue
		}
		if _, ok := seen[m.Name]; !ok {
			seen[m.Name] = m
		}
	}
	out := make([]spi.ExternalModule, 0, len(seen))
	for _, m := range seen {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func dedupSortedInclusions(in []spi.ExplicitInclude) []spi.ExplicitInclude {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]spi.ExplicitInclude, len(in))
	for _, inc := range in {
		norm := normalizeRelSlash(inc.Path)
		if norm == "" {
			continue
		}
		inc.Path = norm
		if _, ok := seen[norm]; !ok {
			seen[norm] = inc
		}
	}
	out := make([]spi.ExplicitInclude, 0, len(seen))
	for _, inc := range seen {
		out = append(out, inc)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out
}
