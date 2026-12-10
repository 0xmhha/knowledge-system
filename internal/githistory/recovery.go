// Package githistory selects Git commits used by the recovery graph and by
// pinned source identity. It has no dependency on the graph or setup engines.
package githistory

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
)

// Bound cold builds in repositories with many GC-pending commits. CKG and
// CKS must use this same limit for the graph input and its digest.
const defaultRecoveryCommits = 100

var gitRunner = &execguard.Runner{
	DefaultTimeout: execguard.DefaultTimeout,
	MaxOutputBytes: 64 * 1024 * 1024,
	AllowedEnvKeys: execguard.DefaultAllowedEnvKeys(),
}

func runGit(ctx context.Context, repoRoot string, args ...string) (execguard.Result, error) {
	fullArgs := append([]string{"-C", repoRoot}, args...)
	res, err := gitRunner.Run(ctx, "git", fullArgs, execguard.Options{
		IsolatedHome: true,
		ExtraEnv:     execguard.GitIsolatedEnv(),
	})
	if err != nil {
		return res, err
	}
	if res.Truncated {
		return res, fmt.Errorf("git %s: subprocess output exceeded capture limit", strings.Join(args, " "))
	}
	return res, nil
}

// RecoveryCommitIDs returns the sorted commits visible through local reflogs
// or fsck but unreachable from HEAD. The same cap and selection must be used
// by CKG and CKS so a pinned identity describes its recovery graph input.
// Non-Git roots have no recovery input; a failed Git inventory is an error.
func RecoveryCommitIDs(repoRoot string, maxCommits int) ([]string, error) {
	return RecoveryCommitIDsContext(context.Background(), repoRoot, maxCommits)
}

func RecoveryCommitIDsContext(ctx context.Context, repoRoot string, maxCommits int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxCommits <= 0 {
		maxCommits = defaultRecoveryCommits
	}
	if res, err := runGit(ctx, repoRoot, "rev-parse", "--show-toplevel"); err != nil || strings.TrimSpace(string(res.Stdout)) == "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	reachable, err := reachableSet(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("rev-list HEAD: %w", err)
	}
	reflog, err := reflogSHAs(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("read Git reflog: %w", err)
	}
	fsck, err := fsckUnreachable(ctx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("read unreachable Git objects: %w", err)
	}
	for sha := range fsck {
		reflog[sha] = struct{}{}
	}
	var selected []string
	for sha := range reflog {
		if _, hit := reachable[sha]; !hit {
			selected = append(selected, sha)
		}
	}
	sort.Strings(selected)
	if len(selected) > maxCommits {
		selected = selected[:maxCommits]
	}
	return selected, nil
}

func reachableSet(ctx context.Context, root string) (map[string]struct{}, error) {
	res, err := runGit(ctx, root, "rev-list", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, 4096)
	for _, line := range bytes.Split(res.Stdout, []byte{'\n'}) {
		sha := strings.TrimSpace(string(line))
		if len(sha) == 40 {
			set[sha] = struct{}{}
		}
	}
	return set, nil
}

func reflogSHAs(ctx context.Context, root string) (map[string]struct{}, error) {
	res, err := runGit(ctx, root, "reflog", "--all", "--pretty=%H")
	if err != nil {
		return nil, fmt.Errorf("git reflog: %w: %s", err, bytes.TrimSpace(res.Stderr))
	}
	set := map[string]struct{}{}
	for _, line := range bytes.Split(res.Stdout, []byte{'\n'}) {
		sha := strings.TrimSpace(string(line))
		if len(sha) == 40 {
			set[sha] = struct{}{}
		}
	}
	return set, nil
}

func fsckUnreachable(ctx context.Context, root string) (map[string]struct{}, error) {
	// Git versions differ in which stream carries fsck findings.
	res, err := runGit(ctx, root, "fsck", "--no-reflogs", "--unreachable")
	if err != nil {
		return nil, fmt.Errorf("git fsck: %w: %s", err, bytes.TrimSpace(res.Stderr))
	}
	combined := make([]byte, 0, len(res.Stdout)+1+len(res.Stderr))
	combined = append(combined, res.Stdout...)
	combined = append(combined, '\n')
	combined = append(combined, res.Stderr...)
	set := map[string]struct{}{}
	for _, line := range bytes.Split(combined, []byte{'\n'}) {
		fields := strings.Fields(string(line))
		if len(fields) == 3 && (fields[0] == "unreachable" || fields[0] == "dangling") &&
			fields[1] == "commit" && len(fields[2]) == 40 {
			set[fields[2]] = struct{}{}
		}
	}
	return set, nil
}
