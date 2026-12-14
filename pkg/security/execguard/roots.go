package execguard

import (
	"context"
	"slices"
)

// untrustedRootsKey is the context key WithUntrustedRoots stores roots under.
type untrustedRootsKey struct{}

// WithUntrustedRoots returns a copy of ctx that also carries roots, untrusted
// directories no command run with it may take a program from. Runner.Run
// adds them to the guard it builds from Options.RepoRoot: a binary inside
// any of them is refused and their PATH entries are dropped from the
// child's PATH. Use it when commands work on a copy of an untrusted
// repository: the copy is RepoRoot and the original is one of roots, which
// the copy's guard alone would treat as trusted. Empty roots are ignored;
// roots already on ctx are kept.
func WithUntrustedRoots(ctx context.Context, roots ...string) context.Context {
	merged := slices.Clone(UntrustedRoots(ctx))
	for _, root := range roots {
		if root != "" && !slices.Contains(merged, root) {
			merged = append(merged, root)
		}
	}
	return context.WithValue(ctx, untrustedRootsKey{}, merged)
}

// UntrustedRoots returns the roots WithUntrustedRoots put on ctx, or nil.
// The caller must not modify the returned slice.
func UntrustedRoots(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	roots, _ := ctx.Value(untrustedRootsKey{}).([]string)
	return roots
}

// contextGuard returns the guard Run applies for repoRoot and the roots on
// ctx, and whether there is anything to guard.
func contextGuard(ctx context.Context, repoRoot string) (RepoGuard, bool) {
	extra := UntrustedRoots(ctx)
	switch {
	case repoRoot != "":
		return NewRepoGuard(repoRoot, extra...), true
	case len(extra) > 0:
		return NewRepoGuard(extra[0], extra[1:]...), true
	default:
		return RepoGuard{}, false
	}
}
