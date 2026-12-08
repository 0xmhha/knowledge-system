package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Blue-green reindex orchestration (reindex-migration-design §4/§5).
//
// Layout: a dataset root holds immutable version directories and a `current`
// symlink that points at the active one:
//
//	<dataset>/<version>/{graph,vector}   # a completed, aligned build
//	<dataset>/current -> <version>       # what serving resolves
//
// Reindex builds a NEW version, runs the pre-promote gate suite, and only then
// flips `current` atomically. A crash mid-build leaves `current` on the old
// version (the live index is never partial); rollback re-points it. The fused
// server resolves `current` once at startup and pins it, so a reader sees the
// old or the new target, never a missing one — serving restart (adopting the
// new version) is the instance-level blue-green step, out of scope here.

// validateVersion rejects version labels that are not a single, safe directory
// name. The label becomes both a build subdirectory (dataset/<version>) and a
// promote symlink target, so a value like "current", "..", or "a/b" would
// escape the dataset root or build straight through the live `current` symlink,
// corrupting the served index before the gate runs.
func validateVersion(version string) error {
	switch {
	case version == "":
		return fmt.Errorf("reindex: version is required")
	case version == "current":
		return fmt.Errorf("reindex: version %q is reserved (it is the live pointer)", version)
	case version != filepath.Base(version) || strings.ContainsRune(version, filepath.Separator):
		return fmt.Errorf("reindex: version %q must be a single path element", version)
	case strings.HasPrefix(version, "."):
		return fmt.Errorf("reindex: version %q must not start with a dot", version)
	}
	return nil
}

// NewVersion returns a fresh, sortable version label for a reindex when the
// caller does not pin one: "v<unix-seconds>". Monotonic across reindexes of a
// dataset, so version directories order chronologically.
func NewVersion() string {
	return fmt.Sprintf("v%d", time.Now().UTC().Unix())
}

// reindexLock serializes every dataset mutation using a persistent inode.
// PID/time are diagnostic only; the OS releases ownership on process exit.
// Previous O_EXCL writers must be stopped before upgrading to this protocol.
type reindexLock struct{ file *os.File }

const mutationLockProtocol = "os-flock-v1"

func acquireReindexLock(dataset string) (*reindexLock, error) {
	if err := os.MkdirAll(dataset, 0o755); err != nil {
		return nil, fmt.Errorf("reindex: prepare dataset dir: %w", err)
	}
	path := filepath.Join(dataset, ".reindex.lock")
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("reindex: open mutation lock: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	success := false
	defer func() {
		if !success {
			_ = file.Close()
		}
	}()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		return nil, fmt.Errorf("reindex: mutation lock must be a regular file with one link")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("reindex: another reindex or promotion is in progress: %w", ErrDatasetWriterBusy)
	}
	// The acquired OS lock settles modern ownership. A pre-upgrade live PID
	// is still protected regardless of timestamp; never unlink its inode.
	data, err := io.ReadAll(io.LimitReader(file, 4096))
	if err != nil || len(data) == 4096 {
		return nil, fmt.Errorf("reindex: cannot inspect legacy mutation lock")
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(data) != 0 && (len(lines) < 3 || lines[2] != mutationLockProtocol) {
		pid, err := strconv.Atoi(lines[0])
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("reindex: malformed legacy lock; stop old writers and review it before migration")
		}
		if err := unix.Kill(pid, 0); err != unix.ESRCH {
			return nil, fmt.Errorf("reindex: legacy writer may still be alive; stop it before lock migration")
		}
	}
	if err := file.Truncate(0); err != nil {
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(file, "%d\n%d\n%s\n", os.Getpid(), time.Now().UTC().Unix(), mutationLockProtocol); err != nil {
		return nil, err
	}
	success = true
	return &reindexLock{file: file}, nil
}

func (l *reindexLock) release() {
	if l != nil && l.file != nil {
		// Close ownership only after every inherited child descriptor closes.
		_ = l.file.Close()
		l.file = nil // Keep the inode: unlinking splits contenders into two locks.
	}
}

// Promote atomically points <dataset>/current at <version> (a temp relative
// symlink renamed over `current`, so a concurrent reader resolving `current`
// sees the old or the new target, never a missing one). It returns the version
// `current` pointed at before the swap ("" if none) so the caller can record a
// rollback target. The version directory must already exist.
func Promote(dataset, version string) (prev string, err error) {
	return promote(dataset, version, false)
}

// PromoteReviewedCandidate is called only after the patch review workflow has
// checked criterion decisions and the candidate's test report. Ordinary
// promote/rollback refuse a held candidate.
func PromoteReviewedCandidate(dataset, version, patchID, decisionsSHA256 string) (prev string, err error) {
	return promoteReviewedCandidate(dataset, version, "", patchID, decisionsSHA256)
}

// PromoteReviewedCandidateIfBase performs the final active-base check while
// holding the same lock used by every current-pointer swap. An earlier check
// in the review workflow cannot protect against another concurrent promotion.
func PromoteReviewedCandidateIfBase(dataset, version, expectedBase, patchID, decisionsSHA256 string) (prev string, err error) {
	if err := validateVersion(expectedBase); err != nil {
		return "", err
	}
	return promoteReviewedCandidate(dataset, version, expectedBase, patchID, decisionsSHA256)
}

func promoteReviewedCandidate(dataset, version, expectedBase, patchID, decisionsSHA256 string) (prev string, err error) {
	return withPromotionLock(dataset, func() (string, error) {
		if expectedBase != "" {
			current, err := os.Readlink(filepath.Join(dataset, "current"))
			if err != nil || (current != expectedBase && current != version) {
				return "", fmt.Errorf("patch base is no longer current")
			}
		}
		return promoteReviewedCandidateLocked(dataset, version, expectedBase, patchID, decisionsSHA256)
	})
}

func promoteReviewedCandidateLocked(dataset, version, expectedBase, patchID, decisionsSHA256 string) (prev string, err error) {
	if patchID == "" || len(decisionsSHA256) != 64 {
		return "", fmt.Errorf("reviewed promote needs patch and decision digest")
	}
	vdir, err := versionPathForReview(dataset, version)
	if err != nil {
		return "", err
	}
	identity, err := InspectVersionIdentity(vdir)
	if err != nil || identity == nil {
		return "", fmt.Errorf("reviewed promote needs pinned candidate: %v", err)
	}
	var hold struct {
		ProjectID  string `json:"project_id"`
		DatasetID  string `json:"dataset_id"`
		SnapshotID string `json:"snapshot_id"`
	}
	if err := readJSON(filepath.Join(vdir, "review-hold.json"), &hold); err != nil {
		return "", err
	}
	if hold.ProjectID != identity.Source.ProjectID || hold.DatasetID != identity.DatasetID || hold.SnapshotID != identity.Source.SnapshotID {
		return "", fmt.Errorf("review hold differs from candidate")
	}
	releasePath := filepath.Join(vdir, "review-release.json")
	release := map[string]string{
		"project_id": hold.ProjectID, "dataset_id": hold.DatasetID, "snapshot_id": hold.SnapshotID,
		"patch_id": patchID, "decisions_sha256": decisionsSHA256}
	if err := validateExistingReviewRelease(releasePath, release); err != nil {
		return "", err
	}
	intentPath := filepath.Join(vdir, "review-intent.json")
	current, readErr := os.Readlink(filepath.Join(dataset, "current"))
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", readErr
	}
	intent := make(map[string]string, len(release)+1)
	for key, value := range release {
		intent[key] = value
	}
	intent["base_version"] = current
	if current == version {
		// Recovery must prove the same pre-swap approval, including its base.
		var saved map[string]string
		if err := readJSON(intentPath, &saved); err != nil {
			return "", fmt.Errorf("reviewed recovery needs durable intent: %w", err)
		}
		intent["base_version"] = saved["base_version"]
		if expectedBase != "" && expectedBase != saved["base_version"] {
			return "", fmt.Errorf("reviewed recovery base differs")
		}
		if err := validateExistingReviewRelease(intentPath, intent); err != nil {
			return "", err
		}
		if hasReaderProtocol(vdir) {
			if err := prepareReaderLease(dataset, version); err != nil {
				return "", fmt.Errorf("%w: reader lease: %v", ErrDurabilityUncertain, err)
			}
		}
		if err := flushCandidate(vdir); err != nil {
			return "", fmt.Errorf("%w: %v", ErrDurabilityUncertain, err)
		}
		if err := syncCurrentParent(dataset); err != nil {
			return saved["base_version"], err
		}
		if err := writeReviewRelease(releasePath, release); err != nil {
			return saved["base_version"], fmt.Errorf("%w: %v", ErrDurabilityUncertain, err)
		}
		if err := recordRollbackTargets(dataset, saved["base_version"], false); err != nil {
			return saved["base_version"], fmt.Errorf("%w: %v", ErrDurabilityUncertain, err)
		}
		return saved["base_version"], nil
	}
	if err := validateExistingReviewRelease(intentPath, intent); err != nil {
		return "", err
	}
	if err := writeReviewRelease(intentPath, intent); err != nil {
		return "", err
	}
	prev, err = promoteLocked(dataset, version, true)
	if err != nil {
		return prev, err
	}
	// Publish the reusable rollback marker only after this reviewed candidate
	// has actually become current. A failed swap cannot leave a bypass marker.
	if err := writeReviewRelease(releasePath, release); err != nil {
		return prev, fmt.Errorf("%w: %v", ErrDurabilityUncertain, err)
	}
	return prev, nil
}

func validateExistingReviewRelease(path string, value map[string]string) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	old, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !bytes.Equal(old, data) {
		return fmt.Errorf("review release marker already exists with different bytes")
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("review marker must be regular")
	}
	return nil
}

func writeReviewRelease(path string, value map[string]string) error {
	if err := durabilityStep("review-marker", path); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := validateExistingReviewRelease(path, value); err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		if err := syncArtifact(path); err != nil {
			return err
		}
		return syncDirectory(filepath.Dir(path))
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".review-marker-*")
	if err != nil {
		return err
	}
	// Best-effort cleanup; after a successful rename the temp name no longer exists.
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	// The common mutation lock and the byte comparison above prohibit replacement
	// with a different approval. Atomic rename never leaves a partial marker.
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func versionPathForReview(dataset, version string) (string, error) {
	if err := validateVersion(version); err != nil {
		return "", err
	}
	return filepath.Join(dataset, version), nil
}

func promote(dataset, version string, reviewed bool) (prev string, err error) {
	return withPromotionLock(dataset, func() (string, error) {
		return promoteLocked(dataset, version, reviewed)
	})
}

func withPromotionLock(dataset string, action func() (string, error)) (string, error) {
	lock, err := acquireReindexLock(dataset)
	if err != nil {
		return "", fmt.Errorf("promote: another promotion or reindex is in progress: %w", err)
	}
	defer lock.release()
	return withPointerLock(dataset, action)
}

// Retain the old pointer lock as an additional upgrade boundary. Reindex
// already owns the dataset lock when it calls this private function.
func withPointerLock(dataset string, action func() (string, error)) (string, error) {
	return withPointerLockContext(context.Background(), dataset, action)
}

func withPointerLockContext(ctx context.Context, dataset string, action func() (string, error)) (string, error) {
	fd, err := unix.Open(filepath.Join(dataset, ".promotion.lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", fmt.Errorf("promote: open promotion lock: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", fmt.Errorf("promote: invalid promotion lock")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return "", fmt.Errorf("promote: another promotion is in progress")
	}
	// Unlock is best-effort: closing fd (deferred above) releases the lock anyway.
	defer func() { _ = unix.Flock(fd, unix.LOCK_UN) }()
	if err := reconcileManagedPublicationLocked(ctx, dataset); err != nil {
		return "", fmt.Errorf("%w: %w", ErrPublicationUnresolved, err)
	}
	return action()
}

func promoteLocked(dataset, version string, reviewed bool) (prev string, err error) {
	return promoteLockedContext(context.Background(), dataset, version, reviewed)
}

func promoteLockedContext(ctx context.Context, dataset, version string, reviewed bool) (prev string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateVersion(version); err != nil {
		return "", err
	}
	vdir := filepath.Join(dataset, version)
	if _, err := os.Lstat(filepath.Join(vdir, "review-hold.json")); err == nil && !reviewed {
		if _, releaseErr := os.Lstat(filepath.Join(vdir, "review-release.json")); releaseErr != nil {
			return "", fmt.Errorf("promote: version %q requires explicit patch review", version)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	fi, err := os.Lstat(vdir)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("promote: version %q not found under %s", version, dataset)
	}
	targetIdentity, err := verifyVersionIdentityContext(ctx, vdir)
	if err != nil {
		return "", fmt.Errorf("promote: target identity: %w", err)
	}
	if _, err := os.Lstat(filepath.Join(vdir, "review-hold.json")); err == nil && !reviewed {
		var release struct {
			ProjectID       string `json:"project_id"`
			DatasetID       string `json:"dataset_id"`
			SnapshotID      string `json:"snapshot_id"`
			PatchID         string `json:"patch_id"`
			DecisionsSHA256 string `json:"decisions_sha256"`
		}
		info, statErr := os.Lstat(filepath.Join(vdir, "review-release.json"))
		if statErr != nil || !info.Mode().IsRegular() || readJSON(filepath.Join(vdir, "review-release.json"), &release) != nil ||
			targetIdentity == nil || release.ProjectID != targetIdentity.Source.ProjectID ||
			release.DatasetID != targetIdentity.DatasetID || release.SnapshotID != targetIdentity.Source.SnapshotID ||
			release.PatchID == "" || len(release.DecisionsSHA256) != 64 {
			return "", fmt.Errorf("promote: review release marker is missing or differs from candidate")
		}
	}
	current := filepath.Join(dataset, "current")
	if t, rerr := os.Readlink(current); rerr == nil {
		if err := validateVersion(t); err != nil {
			return "", fmt.Errorf("promote: unsafe current target: %w", err)
		}
		prev = t
		if targetIdentity != nil {
			currentIdentity, err := verifyVersionIdentityContext(ctx, filepath.Join(dataset, t))
			if err != nil {
				return prev, fmt.Errorf("promote: current identity: %w", err)
			}
			if currentIdentity != nil && currentIdentity.Source.ProjectID != targetIdentity.Source.ProjectID {
				return prev, fmt.Errorf("promote: cannot mix project IDs in one dataset root")
			}
		}
	} else if !os.IsNotExist(rerr) {
		return "", fmt.Errorf("promote: current is not a readable version pointer: %w", rerr)
	}
	if hasReaderProtocol(vdir) {
		if err := prepareReaderLease(dataset, version); err != nil {
			return prev, fmt.Errorf("promote: reader lease: %w", err)
		}
	}
	if err := flushCandidateContext(ctx, vdir); err != nil {
		return prev, fmt.Errorf("promote: candidate persistence: %w", err)
	}
	proof, err := beginManagedPublication(ctx, dataset, version, prev, targetIdentity)
	if err != nil {
		return prev, err
	}
	// Keep the existing rollback reference until this swap has become durable.
	if prev != version {
		if err := recordRollbackTargets(dataset, prev, true); err != nil {
			return prev, err
		}
	}
	tmp := filepath.Join(dataset, fmt.Sprintf(".current.tmp-%d", os.Getpid()))
	_ = os.Remove(tmp)
	if err := os.Symlink(version, tmp); err != nil { // relative target: the version name
		return prev, fmt.Errorf("promote: stage symlink: %w", err)
	}
	// Best-effort cleanup; after a successful rename the staged link no longer exists.
	defer func() { _ = os.Remove(tmp) }()
	if err := durabilityStep("before-rename", current); err != nil {
		return prev, err
	}
	// Once renamed, finish durability regardless of cancellation.
	if err := ctx.Err(); err != nil {
		return prev, err
	}
	if err := os.Rename(tmp, current); err != nil {
		_ = os.Remove(tmp)
		return prev, fmt.Errorf("promote: swap current: %w", err)
	}
	if err := durabilityStep("after-rename", current); err != nil {
		return prev, fmt.Errorf("%w: %v", ErrDurabilityUncertain, err)
	}
	if err := syncCurrentParent(dataset); err != nil {
		return prev, err
	}
	if prev != version {
		if err := recordRollbackTargets(dataset, prev, false); err != nil {
			return prev, fmt.Errorf("%w: %v", ErrDurabilityUncertain, err)
		}
	}
	if proof != nil {
		if _, err := finishManagedPublication(dataset, *proof, "committed"); err != nil {
			return prev, fmt.Errorf("%w: %w", ErrDurabilityUncertain, err)
		}
	}
	return prev, nil
}

// Rollback re-points current at a prior version (the same atomic swap).
func Rollback(dataset, version string) error {
	_, err := Promote(dataset, version)
	return err
}

// GateOptions parameterizes the pre-promote gate suite.
type GateOptions struct {
	// PublicationID binds a scoped job to the durable managed transition.
	// Empty uses a fresh CLI history ID on managed roots; legacy roots stay unchanged.
	PublicationID string
	// Scoped callers recheck mutable request pins while the dataset lock is
	// held. Nil preserves the existing CLI behavior.
	BeforeCandidate func(context.Context) error
	// Publish wraps the checked pointer swap while both mutation locks are
	// held, so cancellation/base CAS and the publication result share a boundary.
	Publish         func(context.Context, func() (string, error)) (string, error)
	CaptureLimits   CaptureLimits
	ExternalOrigins []CaptureOrigin
	// HoldForReview keeps a fully gated immutable candidate off current until
	// an explicit patch decision workflow promotes it.
	HoldForReview bool
	// GraphBin is the graph CLI for the validate/audit gates (default "ckg").
	GraphBin string
	// Src is the source tree; when set the (soft) ckg audit gate runs.
	Src string
	// OriginalSrc is the mutable source captured before staging. Tests and
	// audits use Src (the staged copy); the snapshot drift gate uses this path.
	OriginalSrc string
	// MinCanonicalRatio is the floor for canonical_id coverage
	// (CanonicalCount/SymbolCount). Zero disables the check.
	MinCanonicalRatio float64
	// TestCommand is an optional argv run against the pinned, clean source
	// after the candidate indexes pass structural gates and before promotion.
	TestCommand []string
	// ExpectedSourceCommit, when set, enforces committed mode at promotion.
	// A dirty or moved source tree, or an index from another commit, fails.
	ExpectedSourceCommit string
	// ExpectedSourceSnapshot pins the exact tracked bytes at build start.
	// Empty means a legacy commit-only build.
	ExpectedSourceSnapshot SourceIdentity
	ExpectedInputDigest    string
	ExpectedDatasetID      string
}

// gateVecManifest is the read-only projection of the vector manifest the gate
// needs (counts for the chunk/canonical gates).
type gateVecManifest struct {
	ChunkCount     int `json:"chunk_count"`
	SymbolCount    int `json:"symbol_count"`
	CanonicalCount int `json:"canonical_count"`
}

// Gate runs the pre-promote checks against a built version directory
// (<dataset>/<version>). It returns an error the moment a HARD gate fails, so
// the caller leaves `current` unchanged. The ckg-audit gate is soft (a warning,
// not a failure). Gates: ckg validate (structural), verify-align
// (commit+digest+schema≥1.19), vector chunk_count>0, canonical_id coverage,
// ckg audit (soft).
func Gate(ctx context.Context, dataset, version string, o GateOptions, r Runner, emit func(Event)) error {
	if IsV2VersionDir(filepath.Join(dataset, version)) {
		return gateV2(ctx, dataset, version, o, emit)
	}
	warn := func(msg string) {
		if emit != nil {
			emit(Event{Time: time.Now().UTC(), Step: "reindex-gate", Type: "warning", Message: msg})
		}
	}
	graphBin := o.GraphBin
	if graphBin == "" {
		graphBin = "ckg"
	}
	vdir := filepath.Join(dataset, version)
	graphDir := filepath.Join(vdir, "graph")
	vectorDir := filepath.Join(vdir, "vector")

	// 1. Structural graph validation (hard).
	if err := r.Run(ctx, Step{
		ID: "reindex-gate", Title: "gate: ckg validate",
		Cmd: []string{graphBin, "validate", "--graph", graphDir},
	}, emit); err != nil {
		return fmt.Errorf("gate: ckg validate failed: %w", err)
	}

	// 2. Coordinate alignment (hard): same commit, matching digest pin, schema>=1.19.
	if err := VerifyAlignment(graphDir, vectorDir, emit); err != nil {
		return fmt.Errorf("gate: %w", err)
	}
	if o.ExpectedSourceSnapshot.SnapshotID != "" {
		if err := VerifyCandidateIdentity(vdir, o.ExpectedSourceSnapshot, o.ExpectedInputDigest); err != nil {
			return fmt.Errorf("gate: %w", err)
		}
		var candidate DatasetIdentity
		if err := readJSON(filepath.Join(vdir, "dataset-identity.json"), &candidate); err != nil || candidate.DatasetID != o.ExpectedDatasetID {
			return fmt.Errorf("gate: candidate dataset ID differs from pre-build identity: %v", err)
		}
	}

	// 3 & 4. Vector chunk count + canonical_id coverage (hard).
	var vm gateVecManifest
	if err := readJSON(filepath.Join(vectorDir, "manifest.json"), &vm); err != nil {
		return fmt.Errorf("gate: read vector manifest: %w", err)
	}
	if vm.ChunkCount <= 0 {
		return fmt.Errorf("gate: vector index has %d chunks — refusing to promote an empty index", vm.ChunkCount)
	}
	if o.MinCanonicalRatio > 0 {
		if vm.SymbolCount == 0 {
			return fmt.Errorf("gate: canonical coverage unverifiable — vector manifest reports 0 symbol chunks")
		}
		ratio := float64(vm.CanonicalCount) / float64(vm.SymbolCount)
		if ratio < o.MinCanonicalRatio {
			return fmt.Errorf("gate: canonical_id coverage %.1f%% (%d/%d) < %.1f%% — vector<->graph join too sparse",
				ratio*100, vm.CanonicalCount, vm.SymbolCount, o.MinCanonicalRatio*100)
		}
	} else if emit != nil {
		// The gate is advertised but disabled at ratio 0; surface that so an
		// operator does not assume canonical coverage was checked.
		emit(Event{Step: "reindex-gate", Type: "warning",
			Message: "canonical_id coverage gate disabled (min_canonical_ratio=0) — join density not verified"})
	}

	// 5. File-set audit (soft): a mismatch is surfaced, not fatal.
	if o.Src != "" {
		if err := r.Run(ctx, Step{
			ID: "reindex-gate", Title: "gate: ckg audit",
			Cmd: []string{graphBin, "audit", "--src", o.Src, "--graph", graphDir},
		}, emit); err != nil {
			warn(fmt.Sprintf("ckg audit reported issues (soft gate, not blocking promote): %v", err))
		}
	}
	if len(o.TestCommand) > 0 {
		var testErr error
		if o.ExpectedSourceSnapshot.SnapshotID != "" {
			testErr = runTestGateWithLimits(ctx, vdir, o.Src, o.TestCommand, o.ExternalOrigins, o.CaptureLimits, o.ExpectedSourceSnapshot)
		} else {
			testErr = runTestGate(ctx, vdir, o.Src, o.TestCommand)
		}
		if err := testErr; err != nil {
			return fmt.Errorf("gate: test command failed: %w", err)
		}
	}
	if o.ExpectedSourceCommit != "" {
		var graph graphManifest
		if err := readJSON(filepath.Join(graphDir, "manifest.json"), &graph); err != nil {
			return fmt.Errorf("gate: read committed source coordinate: %w", err)
		}
		if graph.SrcCommit != o.ExpectedSourceCommit {
			return fmt.Errorf("gate: candidate source commit differs from the pre-build commit")
		}
		clean, err := testGateSourceCleanContext(ctx, o.Src, o.ExpectedSourceCommit)
		if err != nil {
			return fmt.Errorf("gate: verify committed source: %w", err)
		}
		if !clean {
			return fmt.Errorf("gate: source changed during build; current left unchanged")
		}
	}
	if o.ExpectedSourceSnapshot.SnapshotID != "" {
		sourceRoot := o.OriginalSrc
		if sourceRoot == "" {
			sourceRoot = o.Src
		}
		current, err := SnapshotSourceIdentityWithLimits(ctx, sourceRoot, o.ExpectedSourceSnapshot.ProjectID,
			o.ExpectedSourceSnapshot.SourceMode, o.ExpectedSourceSnapshot.SourceCommit, o.CaptureLimits, o.ExternalOrigins...)
		if err != nil {
			return fmt.Errorf("gate: verify source snapshot: %w", err)
		}
		if current != o.ExpectedSourceSnapshot {
			return fmt.Errorf("gate: source snapshot changed during build; current left unchanged")
		}
	}
	return nil
}

// Reindex runs one coordinated blue-green cycle: acquire the dataset lock,
// build a new version directory, gate it, and — only on success — promote it.
// o.Out is the dataset root; the new build lands in o.Out/<version>. On gate
// failure the version dir is kept for diagnosis and `current` is left untouched.
func Reindex(ctx context.Context, o Options, version string, gopt GateOptions, r Runner, emit func(Event)) (result error) {
	bounded, cancel, err := o.WithBuildDeadline(ctx)
	if err != nil {
		return err
	}
	ctx = bounded
	defer cancel()
	defer func() { result = BuildContextError(ctx, result) }()
	gopt.CaptureLimits = o.CaptureLimits()
	if err := checkOutputSpace(ctx, o.Out, 0, o.MinFreeBytes); err != nil {
		return err
	}
	if err := validateVersion(version); err != nil {
		return err
	}
	dataset := o.Out
	if err := CheckMutableTarget(dataset); err != nil {
		return err
	}
	lock, err := acquireReindexLock(dataset)
	if err != nil {
		return err
	}
	defer lock.release()
	ctx = context.WithValue(ctx, mutationLeaseKey{}, lock.file)
	if subprocess, ok := r.(SubprocessRunner); ok && subprocess.GuardianBinary != "" {
		ctx = context.WithValue(ctx, commandGuardianKey{}, subprocess.GuardianBinary)
	}
	if gopt.BeforeCandidate != nil {
		if err := gopt.BeforeCandidate(ctx); err != nil {
			return err
		}
	}

	// Build into the version directory (o.Out/<version>/{graph,vector}).
	vo := o
	vo.Out = filepath.Join(dataset, version)
	if err := checkGCReservedVersion(dataset, version); err != nil {
		return err
	}
	// Every existing version is immutable, including legacy rollback targets.
	if _, err := os.Lstat(vo.Out); err == nil {
		return fmt.Errorf("reindex: version %q already exists; choose a new version", version)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("reindex: inspect version %q: %w", version, err)
	}
	if gopt.ExpectedSourceSnapshot.SnapshotID == "" {
		if err := CheckLegacyReindex(dataset); err != nil {
			return err
		}
	}
	var captured CapturedSource
	var buildCleanup func() error
	var trackedBuild bool
	defer func() {
		if buildCleanup != nil && !trackedBuild {
			_ = buildCleanup()
		}
	}()
	if gopt.ExpectedSourceSnapshot.SnapshotID != "" {
		captured, err = CaptureSourceContext(ctx, CaptureOptions{Root: o.Src, Out: vo.Out,
			ProjectID: o.ProjectID, SourceMode: gopt.ExpectedSourceSnapshot.SourceMode,
			SourceCommit: gopt.ExpectedSourceSnapshot.SourceCommit, ExternalOrigins: o.ExternalOrigins,
			MaxHistoryBytes: o.MaxGitHistoryBytes, MaxFiles: o.MaxCaptureFiles, MaxFileBytes: o.MaxCaptureFileBytes, MaxTotalBytes: o.MaxCaptureTotalBytes, MinFreeBytes: o.MinFreeBytes})
		if err != nil {
			return fmt.Errorf("reindex: retain source bytes: %w", err)
		}
		if captured.Identity != gopt.ExpectedSourceSnapshot {
			return fmt.Errorf("reindex: captured source differs from pre-build identity")
		}
		status, err := candidateResources(ctx, dataset, captured, o)
		if emit != nil {
			emit(Event{Time: time.Now().UTC(), Step: "reindex-resources", Type: "status", Resources: &status})
		}
		if err != nil {
			return err
		}

		var stageParent string
		var releaseStage func() error
		if managedHash.MatchString(gopt.ExpectedDatasetID) && (captured.Identity.SourceMode == "snapshot-only" || captured.Identity.GitArchivePolicy != "") {
			stageParent, releaseStage, err = newBuildStaging(ctx, vo.Out, captured.Identity, gopt.ExpectedDatasetID, gopt.PublicationID)
			trackedBuild = true
		} else {
			stageParent, err = os.MkdirTemp("", "cks-build-source-")
			releaseStage = func() error { return os.RemoveAll(stageParent) }
		}
		if err != nil {
			return fmt.Errorf("reindex: prepare owned build source: %w", err)
		}
		ctx = context.WithValue(ctx, buildScratchKey{}, stageParent)
		buildRoot := filepath.Join(stageParent, "tree")
		buildCleanup, err = captured.MaterializeBuildTreeContext(ctx, buildRoot)
		if err != nil {
			if !trackedBuild {
				_ = releaseStage()
			}
			return fmt.Errorf("reindex: materialize captured source: %w", err)
		}
		cleanupTree := buildCleanup
		buildCleanup = func() error {
			if err := cleanupTree(); err != nil {
				return err
			}
			return releaseStage()
		}

		if err := captured.VerifyAgainstContext(ctx, buildRoot); err != nil {
			return fmt.Errorf("reindex: staged source differs from capture: %w", err)
		}
		vo.Src = buildRoot
		vo.LogicalSrcRoot = o.Src
	}
	var capturePermission *CapturedSource
	if captured.Identity.SnapshotID != "" {
		capturePermission = &captured
	}
	plan, err := buildPlan(vo, capturePermission)
	if err != nil {
		return fmt.Errorf("reindex: plan: %w", err)
	}
	if err := Execute(ctx, plan, r, emit); err != nil {
		return fmt.Errorf("reindex: build version %s: %w", version, err)
	}
	if captured.Identity.SnapshotID != "" {
		if err := captured.VerifyBlobsContext(ctx); err != nil {
			return fmt.Errorf("reindex: %w", err)
		}
		if err := captured.VerifyAgainstContext(ctx, vo.Src); err != nil {
			return fmt.Errorf("reindex: staged source changed during build: %w", err)
		}
		if err := VerifyEngineInputs(vo.Out, captured); err != nil {
			return fmt.Errorf("reindex: %w", err)
		}
	}
	if gopt.ExpectedSourceSnapshot.SnapshotID != "" {
		current, err := SnapshotSourceIdentityWithLimits(ctx, o.Src, o.ProjectID,
			gopt.ExpectedSourceSnapshot.SourceMode, gopt.ExpectedSourceSnapshot.SourceCommit, o.CaptureLimits(), o.ExternalOrigins...)
		if err != nil {
			return fmt.Errorf("reindex: verify source after build: %w", err)
		}
		if current != gopt.ExpectedSourceSnapshot {
			return fmt.Errorf("reindex: source changed during build")
		}
		inputs, err := ConfiguredInputDigest(o)
		if err != nil || inputs != gopt.ExpectedInputDigest {
			return fmt.Errorf("reindex: build inputs changed during build: %v", err)
		}
		identity, err := PublishCandidateIdentity(vo.Out, current, inputs)
		if err != nil {
			return fmt.Errorf("reindex: publish candidate identity: %w", err)
		}
		if identity.DatasetID != gopt.ExpectedDatasetID {
			return fmt.Errorf("reindex: embedding identity changed during build; current left unchanged")
		}
	}

	if gopt.GraphBin == "" {
		gopt.GraphBin = o.GraphBin
	}
	if captured.Identity.SnapshotID != "" {
		gopt.Src = vo.Src
	} else if gopt.Src == "" {
		gopt.Src = o.Src
	}
	if gopt.OriginalSrc == "" {
		gopt.OriginalSrc = o.Src
	}
	if err := Gate(ctx, dataset, version, gopt, r, emit); err != nil {
		return fmt.Errorf("reindex: %w (current left unchanged; version %s kept for diagnosis)", err, version)
	}
	if captured.Identity.SnapshotID != "" {
		if err := captured.VerifyBlobsContext(ctx); err != nil {
			return fmt.Errorf("reindex: %w (current left unchanged)", err)
		}
		if err := captured.VerifyAgainstContext(ctx, vo.Src); err != nil {
			return fmt.Errorf("reindex: staged source changed before promotion: %w", err)
		}
	}
	if gopt.ExpectedSourceSnapshot.SnapshotID != "" {
		inputs, err := ConfiguredInputDigest(o)
		if err != nil || inputs != gopt.ExpectedInputDigest {
			return fmt.Errorf("reindex: build inputs changed before promotion; current left unchanged: %v", err)
		}
	}
	if buildCleanup != nil {
		if err := buildCleanup(); err != nil {
			return fmt.Errorf("reindex: remove temporary build tree: %w", err)
		}
		buildCleanup = nil
	}
	if gopt.ExpectedSourceSnapshot.SnapshotID != "" {
		if err := prepareReaderProtocol(dataset, version); err != nil {
			return fmt.Errorf("reindex: prepare GC reader protocol: %w", err)
		}
	}
	status, err := candidateResources(ctx, dataset, CapturedSource{}, o)
	if err != nil {
		return err
	}
	status.SourceFiles = len(captured.Files)
	for _, f := range captured.Files {
		status.SourceBytes += f.Size
	}
	if captured.GitHistory != nil {
		status.GitHistoryBytes = captured.GitHistory.BundleBytes
	}
	status.ActualCandidateBytes, err = candidateLogicalBytes(ctx, vo.Out)
	if err != nil {
		return err
	}
	status.EstimateScope = "pre-promotion measured candidate; staging removed; engine output not predicted"
	if emit != nil {
		emit(Event{Time: time.Now().UTC(), Step: "reindex-resources", Type: "status", Resources: &status})
	}
	if gopt.HoldForReview {
		base := ""
		if current, err := os.Readlink(filepath.Join(dataset, "current")); err == nil {
			base = current
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("reindex: inspect current before review hold: %w", err)
		}
		if err := writeJSONAtomic(filepath.Join(vo.Out, "review-hold.json"), map[string]string{
			"project_id": captured.Identity.ProjectID, "dataset_id": gopt.ExpectedDatasetID,
			"snapshot_id": captured.Identity.SnapshotID, "base_version": base}); err != nil {
			return fmt.Errorf("reindex: record review hold: %w", err)
		}
		if err := flushCandidateContext(ctx, vo.Out); err != nil {
			return fmt.Errorf("reindex: persist review candidate: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if emit != nil {
			emit(Event{Time: time.Now().UTC(), Step: "reindex-review", Type: "done",
				Message: fmt.Sprintf("validated %s; held for explicit review", version)})
		}
		return nil
	}

	if gopt.PublicationID != "" {
		ctx = context.WithValue(ctx, managedPublicationKey{}, gopt.PublicationID)
	}
	prev, err := withPointerLockContext(ctx, dataset, func() (string, error) {
		if gopt.Publish != nil {
			return gopt.Publish(ctx, func() (string, error) { return promoteLockedContext(ctx, dataset, version, false) })
		}
		return promoteLockedContext(ctx, dataset, version, false)
	})
	if err != nil {
		return err
	}
	if emit != nil {
		msg := fmt.Sprintf("promoted %s → current", version)
		if prev != "" {
			msg += fmt.Sprintf(" (was %s; rollback: knowledge-setup --rollback %s)", prev, prev)
		}
		emit(Event{Time: time.Now().UTC(), Step: "reindex-promote", Type: "done", Message: msg})
	}
	return nil
}
