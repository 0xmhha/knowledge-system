package execguardtest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// plantedOutputPrefix starts the standard output of every planted tool, so
// a test can also tell from a probe's result that a planted tool ran.
const plantedOutputPrefix = "planted "

// Tools is a scratch area for red-team tests of tool resolution. Repo is an
// untrusted repository that ships fake tool binaries; each one creates a
// marker when it runs. Bin is a trusted directory outside Repo that holds
// the tools a probe is meant to find.
type Tools struct {
	tb      testing.TB
	markers string
	planted []string
	// Repo is the untrusted repository root.
	Repo string
	// Bin is the trusted tool directory, outside Repo.
	Bin string
}

// NewTools creates an empty repository and an empty trusted directory. It
// skips the test on Windows, where the fake tools, POSIX shell scripts,
// cannot run.
func NewTools(tb testing.TB) *Tools {
	tb.Helper()
	if runtime.GOOS == "windows" {
		tb.Skip("fake tools are POSIX shell scripts")
	}
	dir := tb.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	f := &Tools{tb: tb,
		markers: filepath.Join(dir, "markers"),
		Repo:    filepath.Join(dir, "repo"),
		Bin:     filepath.Join(dir, "trusted-bin")}
	for _, d := range []string{f.markers, f.Repo, f.Bin} {
		if err := os.MkdirAll(d, dirMode); err != nil {
			tb.Fatalf("execguardtest: mkdir %s: %v", d, err)
		}
	}
	return f
}

// Plant installs an executable at Repo/rel that creates the marker rel
// (with "/" replaced by "_") and prints "planted <rel>". It returns the
// planted file.
func (f *Tools) Plant(rel string) string {
	f.tb.Helper()
	marker := filepath.Join(f.markers, strings.ReplaceAll(rel, "/", "_"))
	path := filepath.Join(f.Repo, filepath.FromSlash(rel))
	f.writeScript(path, ": > "+shellQuote(marker)+"\necho "+shellQuote(plantedOutputPrefix+rel)+"\n")
	if dir := filepath.Dir(path); !slices.Contains(f.planted, dir) {
		f.planted = append(f.planted, dir)
	}
	return path
}

// Trusted installs Bin/name, a shell script running body, and returns it.
func (f *Tools) Trusted(name, body string) string {
	f.tb.Helper()
	path := filepath.Join(f.Bin, name)
	f.writeScript(path, body)
	return path
}

// HostilePath returns a PATH value that puts ".", Repo and every directory
// holding a planted tool ahead of Bin, followed by tail. A child that runs
// in Repo resolves "." there.
func (f *Tools) HostilePath(tail ...string) string {
	entries := append([]string{".", f.Repo}, f.planted...)
	entries = append(entries, f.Bin)
	entries = append(entries, tail...)
	return strings.Join(entries, string(os.PathListSeparator))
}

// Unhardened runs name the way an unprotected caller would: resolved with
// exec.LookPath against this process's PATH, in Repo, with this process's
// environment. It is the control that proves a planted tool is reachable.
// The error is returned, not fatal, because a planted tool may fail.
func (f *Tools) Unhardened(name string, args ...string) (string, error) {
	f.tb.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = f.Repo
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// RequireReachable is the unhardened control. It runs name with
// Unhardened and fails the test unless a planted tool ran, then clears the
// markers so the hardened run that follows starts clean.
func (f *Tools) RequireReachable(name string, args ...string) {
	f.tb.Helper()
	out, err := f.Unhardened(name, args...)
	if len(f.Fired()) == 0 {
		f.tb.Fatalf("control: unhardened %s ran no planted tool (output %q, err %v)", name, out, err)
	}
	f.ClearMarkers()
}

// Fired lists the markers planted tools have created, sorted.
func (f *Tools) Fired() []string {
	f.tb.Helper()
	entries, err := os.ReadDir(f.markers)
	if err != nil {
		f.tb.Fatalf("execguardtest: read markers: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// ClearMarkers removes the markers created so far, so the hardened run of
// a test starts clean after its unhardened control.
func (f *Tools) ClearMarkers() {
	f.tb.Helper()
	entries, err := os.ReadDir(f.markers)
	if err != nil {
		f.tb.Fatalf("execguardtest: read markers: %v", err)
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(f.markers, e.Name())); err != nil {
			f.tb.Fatalf("execguardtest: remove marker: %v", err)
		}
	}
}

// IsPlantedOutput reports whether out came from a planted tool.
func IsPlantedOutput(out string) bool {
	return strings.Contains(out, plantedOutputPrefix)
}

func (f *Tools) writeScript(path, body string) {
	f.tb.Helper()
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		f.tb.Fatalf("execguardtest: mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), scriptMode); err != nil {
		f.tb.Fatalf("execguardtest: write %s: %v", path, err)
	}
}
