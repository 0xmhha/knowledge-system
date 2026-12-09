package setup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/0xmhha/knowledge-system/internal/githistory"
)

// SourceIdentity is calculated from source bytes, executable bits and, for Git
// modes, the selected recovery commits; it excludes the checkout name and absolute path.
// The format is versioned so a changed input policy cannot silently reuse an
// old snapshot ID.
type SourceIdentity struct {
	ProjectID           string `json:"project_id"`
	SourceMode          string `json:"source_mode"`
	SourceCommit        string `json:"source_commit"`
	FileManifestDigest  string `json:"file_manifest_digest"`
	CapturePolicyDigest string `json:"capture_policy_digest"`
	GitRecoveryDigest   string `json:"git_recovery_digest,omitempty"`
	GitArchivePolicy    string `json:"git_archive_policy,omitempty"`
	FileModePolicy      string `json:"file_mode_policy,omitempty"`
	// GitlinkDigest binds committed submodule pointers (path and commit) that
	// are excluded from the file manifest. Empty when there are none.
	GitlinkDigest string `json:"gitlink_digest,omitempty"`
	SnapshotID    string `json:"snapshot_id"`
}

type sourceFile struct {
	OriginID   string `json:"origin_id"`
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Executable bool   `json:"executable,omitempty"`
}

// identityHashFields uses domain separation plus an 8-byte big-endian length
// for each UTF-8 field. Delimiters and JSON key ordering cannot introduce
// tuple collisions. File records are fed in sorted (origin_id,path) order.
func identityHashFields(domain string, fields ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(domain + "\x00"))
	var size [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		_, _ = h.Write(size[:])
		_, _ = h.Write([]byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileManifestDigest(files []sourceFile) string {
	fields := make([]string, 0, len(files)*5)
	for _, f := range files {
		fields = append(fields, f.OriginID, f.Path, f.Kind, fmt.Sprintf("%d", f.Size), f.SHA256)
	}
	return identityHashFields("cks.file-manifest.v2", fields...)
}

const fileModePolicyV1 = "executable-bit-v1"

func fileManifestDigestForPolicy(files []sourceFile, policy string) string {
	if policy == "" {
		return fileManifestDigest(files) // v2-v4 retained manifests
	}
	fields := make([]string, 0, len(files)*6)
	for _, f := range files {
		mode := "regular"
		if f.Executable {
			mode = "executable"
		}
		fields = append(fields, f.OriginID, f.Path, f.Kind, fmt.Sprintf("%d", f.Size), f.SHA256, mode)
	}
	return identityHashFields("cks.file-manifest.v3", fields...)
}

func capturePolicyDigest(mode string) string {
	// Selection rules are deliberately part of source identity. A change to
	// this value requires a new capture-policy version and reindex.
	selection := "walk-skip-generated-directories"
	if mode == "committed" {
		selection = "git-tracked-all"
	}
	return identityHashFields("cks.capture-policy.v2", "capture-policy-2026-10-01.2", mode,
		"regular-only", "reject-sensitive", "reject-symlinks", selection)
}

func sourceSnapshotID(s SourceIdentity) string {
	if s.GitlinkDigest != "" {
		return identityHashFields("cks.snapshot.v6", s.ProjectID, s.SourceMode,
			s.SourceCommit, s.FileManifestDigest, s.CapturePolicyDigest,
			s.GitRecoveryDigest, s.GitArchivePolicy, s.FileModePolicy, s.GitlinkDigest)
	}
	if s.FileModePolicy != "" {
		return identityHashFields("cks.snapshot.v5", s.ProjectID, s.SourceMode,
			s.SourceCommit, s.FileManifestDigest, s.CapturePolicyDigest,
			s.GitRecoveryDigest, s.GitArchivePolicy, s.FileModePolicy)
	}
	if s.GitArchivePolicy != "" {
		return identityHashFields("cks.snapshot.v4", s.ProjectID, s.SourceMode,
			s.SourceCommit, s.FileManifestDigest, s.CapturePolicyDigest,
			s.GitRecoveryDigest, s.GitArchivePolicy)
	}
	if s.GitRecoveryDigest != "" {
		return identityHashFields("cks.snapshot.v3", s.ProjectID, s.SourceMode,
			s.SourceCommit, s.FileManifestDigest, s.CapturePolicyDigest, s.GitRecoveryDigest)
	}
	// Historical pinned versions retain their v2 identity and remain readable.
	return identityHashFields("cks.snapshot.v2", s.ProjectID, s.SourceMode,
		s.SourceCommit, s.FileManifestDigest, s.CapturePolicyDigest)
}

const gitArchivePolicyV1 = "bundle-selected-recovery-refs-v1"

// gitRecoveryDigestContext hashes the same capped commit selection as CKG's
// recovery graph. A zero-commit Git repository still has a nonempty digest.
func gitRecoveryDigestContext(ctx context.Context, root, mode string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if mode == "snapshot-only" {
		return "", nil
	}
	commits, err := githistory.RecoveryCommitIDsContext(ctx, root, 0)
	if err != nil {
		return "", fmt.Errorf("read Git recovery input: %w", err)
	}
	return identityHashFields("cks.git-recovery.v1", commits...), nil
}

func identityHash(domain string, value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(domain+"\x00"), data...))
	return hex.EncodeToString(sum[:]), nil
}

// CommittedSourceIdentity takes a deterministic, conservative inventory of
// all tracked regular files. It fails on symlinks rather than following one
// outside the source. A later engine-specific file selection can narrow the
// inventory only by introducing a new identity format version.
func CommittedSourceIdentity(root, projectID, commit string) (SourceIdentity, error) {
	return SnapshotSourceIdentity(root, projectID, "committed", commit)
}

// SnapshotSourceIdentity inventories exactly the same paths and bytes as
// CaptureSource without writing blobs. This pre-build value is compared to
// the retained candidate and, for mutable modes, to the source at the gate.
func SnapshotSourceIdentity(root, projectID, mode, commit string, externalOrigins ...CaptureOrigin) (SourceIdentity, error) {
	return SnapshotSourceIdentityWithLimits(context.Background(), root, projectID, mode, commit, CaptureLimits{}, externalOrigins...)
}

func SnapshotSourceIdentityWithLimits(ctx context.Context, root, projectID, mode, commit string, limits CaptureLimits, externalOrigins ...CaptureOrigin) (SourceIdentity, error) {
	limits, err := limits.Normalized()
	if err != nil {
		return SourceIdentity{}, err
	}
	if err := ctx.Err(); err != nil {
		return SourceIdentity{}, err
	}
	if projectID == "" || strings.ContainsRune(projectID, 0) ||
		(mode != "committed" && mode != "working-tree" && mode != "snapshot-only") ||
		(mode == "snapshot-only" && commit != "") ||
		(mode != "snapshot-only" && len(commit) != 40) {
		return SourceIdentity{}, fmt.Errorf("source identity requires a project ID and a commit matching its source mode")
	}
	if mode != "snapshot-only" {
		if head, err := captureHeadContext(ctx, root); err != nil || head != commit {
			return SourceIdentity{}, fmt.Errorf("source base commit changed: %v", err)
		}
	}
	recoveryBefore, err := gitRecoveryDigestContext(ctx, root, mode)
	if err != nil {
		return SourceIdentity{}, err
	}
	paths, links, err := captureModeEntriesContext(ctx, root, mode, limits.MaxFiles)
	if err != nil {
		return SourceIdentity{}, err
	}
	opened, err := os.OpenRoot(root)
	if err != nil {
		return SourceIdentity{}, err
	}
	defer func() { _ = opened.Close() }()
	files := make([]sourceFile, 0, len(paths))
	var totalBytes int64
	addFile := func(originID, path string, buf []byte) error {
		if len(files) >= limits.MaxFiles || int64(len(buf)) > limits.MaxTotalBytes-totalBytes {
			return fmt.Errorf("%w: source files=%d bytes=%d", ErrResourceLimit, len(files)+1, totalBytes+int64(len(buf)))
		}
		sum := sha256.Sum256(buf)
		files = append(files, sourceFile{OriginID: originID, Path: filepath.ToSlash(path), Kind: "regular",
			Size: int64(len(buf)), SHA256: hex.EncodeToString(sum[:])})
		totalBytes += int64(len(buf))
		return nil
	}
	for _, path := range paths {
		if path == "" || filepath.IsAbs(path) || path == ".." || strings.HasPrefix(path, "../") || !utf8.ValidString(path) || strings.ContainsRune(path, '\\') {
			return SourceIdentity{}, fmt.Errorf("unsafe tracked source path %q", path)
		}
		buf, executable, err := readCapturedRegularWithModeContext(ctx, opened, path, limits.MaxFileBytes, nil)
		if err != nil {
			return SourceIdentity{}, fmt.Errorf("read tracked source %q: %w", path, err)
		}
		if err := addFile("repo", path, buf); err != nil {
			return SourceIdentity{}, err
		}
		files[len(files)-1].Executable = executable
	}
	origins, err := prepareCaptureOrigins(externalOrigins, "")
	if err != nil {
		return SourceIdentity{}, err
	}
	for _, origin := range origins {
		externalPaths, err := captureExternalPathsContext(ctx, origin.Root, limits.MaxFiles)
		if err != nil {
			return SourceIdentity{}, err
		}
		external, err := os.OpenRoot(origin.Root)
		if err != nil {
			return SourceIdentity{}, err
		}
		for _, path := range externalPaths {
			buf, executable, readErr := readCapturedRegularWithModeContext(ctx, external, path, limits.MaxFileBytes, nil)
			if readErr != nil {
				_ = external.Close()
				return SourceIdentity{}, readErr
			}
			if err := addFile(origin.ID, path, buf); err != nil {
				_ = external.Close()
				return SourceIdentity{}, err
			}
			files[len(files)-1].Executable = executable
		}
		_ = external.Close()
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].OriginID == files[j].OriginID {
			return files[i].Path < files[j].Path
		}
		return files[i].OriginID < files[j].OriginID
	})
	if mode != "snapshot-only" {
		if head, err := captureHeadContext(ctx, root); err != nil || head != commit {
			return SourceIdentity{}, fmt.Errorf("source base commit changed during inventory: %v", err)
		}
	}
	recoveryAfter, err := gitRecoveryDigestContext(ctx, root, mode)
	if err != nil {
		return SourceIdentity{}, err
	}
	if recoveryBefore != recoveryAfter {
		return SourceIdentity{}, fmt.Errorf("git recovery input changed during inventory")
	}
	result := SourceIdentity{ProjectID: projectID, SourceMode: mode, SourceCommit: commit,
		FileManifestDigest: fileManifestDigestForPolicy(files, fileModePolicyV1), CapturePolicyDigest: capturePolicyDigest(mode),
		FileModePolicy:    fileModePolicyV1,
		GitRecoveryDigest: recoveryAfter, GitlinkDigest: gitlinkDigest(links)}
	if mode != "snapshot-only" {
		result.GitArchivePolicy = gitArchivePolicyV1
	}
	result.SnapshotID = sourceSnapshotID(result)
	return result, nil
}

// DatasetIdentity holds build inputs only. Engine output hashes belong in the
// completed manifest and must never feed their own dataset ID.
type DatasetIdentity struct {
	Source            SourceIdentity  `json:"source"`
	EmbeddingIdentity json.RawMessage `json:"embedding_identity"`
	InputDigest       string          `json:"input_digest"`
	DatasetID         string          `json:"dataset_id"`
}

// NewDatasetIdentity preserves the exact model identity emitted by CKV and
// the caller's separately hashed policy/pack inputs. These values can be
// resolved before a build; computing the ID after build is safe only when the
// gate verifies the pre-build values did not drift.
func NewDatasetIdentity(source SourceIdentity, embedding json.RawMessage, inputDigest string) (DatasetIdentity, error) {
	if source.SnapshotID == "" || len(embedding) == 0 || inputDigest == "" || !json.Valid(embedding) {
		return DatasetIdentity{}, fmt.Errorf("dataset identity requires source, embedding and input digest")
	}
	var normalized any
	if err := json.Unmarshal(embedding, &normalized); err != nil {
		return DatasetIdentity{}, err
	}
	canonical, err := json.Marshal(normalized)
	if err != nil {
		return DatasetIdentity{}, err
	}
	result := DatasetIdentity{Source: source, EmbeddingIdentity: canonical, InputDigest: inputDigest}
	recipe := identityHashFields("cks.build-recipe.v2", "schema-contract-2026-10-01.1", string(canonical), inputDigest)
	result.DatasetID = identityHashFields("cks.dataset.v2", source.SnapshotID, recipe)
	return result, nil
}

type inputFile struct {
	Role   string `json:"role"`
	Path   string `json:"path,omitempty"`
	SHA256 string `json:"sha256"`
}

// ConfiguredInputDigest covers optional build inputs by role and byte content.
// It deliberately excludes machine-specific absolute paths and generated
// outputs. A folder uses relative paths so addition/deletion changes the ID.
func ConfiguredInputDigest(o Options) (string, error) {
	inputs := []struct {
		role, path string
		folder     bool
	}{
		{"graph-policy", o.PolicyFile, false},
		{"security-patterns", o.SecurityPatternFile, false},
		{"vector-policy", o.VectorPolicy, false},
		{"filelist", o.FilelistConfig, false},
		{"vector-build-sources", o.VectorBuildSources, false},
		{"glossary", o.GlossaryFile, false},
		{"flow", o.FlowCorpus, false},
		{"semantic-corpus", o.SemanticCorpus, true},
		{"domain-knowledge", o.DomainKnowledge, true},
	}
	documents, err := ExtraDocumentRoots(o)
	if err != nil {
		return "", err
	}
	for index, root := range documents {
		inputs = append(inputs, struct {
			role, path string
			folder     bool
		}{fmt.Sprintf("document-corpus:%02d", index), root, true})
	}
	for _, knowledge := range o.KnowledgeInputs {
		if knowledge.Role == "" || knowledge.Path == "" {
			return "", fmt.Errorf("invalid registered knowledge input")
		}
		inputs = append(inputs, struct {
			role, path string
			folder     bool
		}{role: knowledge.Role, path: knowledge.Path, folder: true})
	}
	var entries []inputFile
	add := func(role, rel, path string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("input %s %q is not a regular file", role, path)
		}
		buf, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(buf)
		entries = append(entries, inputFile{Role: role, Path: filepath.ToSlash(rel), SHA256: hex.EncodeToString(sum[:])})
		return nil
	}
	for _, in := range inputs {
		if in.path == "" {
			continue
		}
		if !in.folder {
			if err := add(in.role, "", in.path); err != nil {
				return "", fmt.Errorf("hash %s input: %w", in.role, err)
			}
			continue
		}
		err := filepath.WalkDir(in.path, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(in.path, path)
			if err != nil {
				return err
			}
			return add(in.role, rel, path)
		})
		if err != nil {
			return "", fmt.Errorf("hash %s input: %w", in.role, err)
		}
	}
	// The run's build options change the scope, so they change the dataset
	// as much as the profile does. Binaries named for the check do not.
	if b := o.BuildOptions; b.set() {
		canon := fmt.Sprintf("goos=%s goarch=%s cgo=%s tags_set=%t tags=%s", b.GOOS, b.GOARCH, b.CGO, b.TagsSet, strings.Join(b.Tags, ","))
		sum := sha256.Sum256([]byte(canon))
		entries = append(entries, inputFile{Role: "build-options", SHA256: hex.EncodeToString(sum[:])})
	}
	if o.IsV2() {
		v2Canon := fmt.Sprintf("engine=v2 max_git_commits=%d", o.MaxGitCommits)
		sum := sha256.Sum256([]byte(v2Canon))
		entries = append(entries, inputFile{Role: "engine-v2", SHA256: hex.EncodeToString(sum[:])})
	}
	bins := []struct{ role, path string }{
		{"engine-ckg", o.GraphBin}, {"engine-ckv", o.VectorBin}, {"orchestrator-cks", o.CksBin},
	}
	if o.IsV2() {
		// CKS v2 builds graph+vector inside graph_v2.db via ckg/cks without ckv.
		bins = []struct{ role, path string }{
			{"engine-ckg", o.GraphBin}, {"orchestrator-cks", o.CksBin},
		}
	}
	for _, bin := range bins {
		if bin.path == "" {
			continue
		}
		path := bin.path
		if !strings.ContainsRune(path, filepath.Separator) {
			resolved, err := exec.LookPath(path)
			if err != nil {
				return "", fmt.Errorf("resolve %s binary: %w", bin.role, err)
			}
			path = resolved
		}
		file, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("hash %s binary: %w", bin.role, err)
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = file.Close()
			return "", fmt.Errorf("%s binary is not a regular file: %v", bin.role, err)
		}
		h := sha256.New()
		_, err = io.Copy(h, file)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			return "", fmt.Errorf("hash %s binary: %v %v", bin.role, err, closeErr)
		}
		entries = append(entries, inputFile{Role: bin.role, SHA256: hex.EncodeToString(h.Sum(nil))})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Role == entries[j].Role {
			return entries[i].Path < entries[j].Path
		}
		return entries[i].Role < entries[j].Role
	})
	return identityHash("cks.build-inputs.v2", struct {
		Platform string      `json:"platform"`
		Contract int         `json:"contract"`
		Files    []inputFile `json:"files"`
	}{runtime.GOOS + "/" + runtime.GOARCH, 2, entries})
}

// PublishCandidateIdentity stamps a completed candidate only after both
// engines have built. The input digest is captured before build; a caller must
// compare it again before promotion. A partial write leaves the candidate
// unpromotable because VerifyCandidateIdentity checks every copy.
func PublishCandidateIdentity(versionDir string, source SourceIdentity, inputDigest string) (DatasetIdentity, error) {
	if IsV2VersionDir(versionDir) {
		return PublishCandidateIdentityV2(versionDir, source, inputDigest)
	}
	vectorPath := filepath.Join(versionDir, "vector", "manifest.json")
	var vector map[string]json.RawMessage
	if err := readJSON(vectorPath, &vector); err != nil {
		return DatasetIdentity{}, fmt.Errorf("read vector identity: %w", err)
	}
	embedding, err := vectorEmbeddingIdentity(vector)
	if err != nil {
		return DatasetIdentity{}, err
	}
	identity, err := NewDatasetIdentity(source, embedding, inputDigest)
	if err != nil {
		return DatasetIdentity{}, err
	}
	for _, engine := range []string{"graph", "vector"} {
		path := filepath.Join(versionDir, engine, "manifest.json")
		var manifest map[string]json.RawMessage
		if err := readJSON(path, &manifest); err != nil {
			return DatasetIdentity{}, err
		}
		var commit string
		_ = json.Unmarshal(manifest["src_commit"], &commit)
		if commit != source.SourceCommit {
			return DatasetIdentity{}, fmt.Errorf("%s commit differs from captured source", engine)
		}
		for key, value := range map[string]string{
			"project_id": source.ProjectID, "snapshot_id": source.SnapshotID,
			"dataset_id": identity.DatasetID, "source_mode": source.SourceMode,
			"file_manifest_digest":  source.FileManifestDigest,
			"capture_policy_digest": source.CapturePolicyDigest,
		} {
			raw := manifest[key]
			if len(raw) == 0 {
				return DatasetIdentity{}, fmt.Errorf("%s native %s missing from builder manifest", engine, key)
			}
			var native string
			if err := json.Unmarshal(raw, &native); err != nil || native != value {
				return DatasetIdentity{}, fmt.Errorf("%s native %s differs from pre-build identity", engine, key)
			}
		}
	}
	if err := writeJSONAtomic(filepath.Join(versionDir, "dataset-identity.json"), identity); err != nil {
		return DatasetIdentity{}, err
	}
	return identity, nil
}

func vectorEmbeddingIdentity(vector map[string]json.RawMessage) (json.RawMessage, error) {
	embedding := vector["embedding_identity_v2"]
	if len(embedding) == 0 || string(embedding) == "null" {
		// Legacy/mock providers have no v2 object. This is still an explicit
		// space identity; Ollama must carry its v2 digest and is rejected below.
		var model, checksum string
		_ = json.Unmarshal(vector["embedding_model"], &model)
		_ = json.Unmarshal(vector["embedding_checksum"], &checksum)
		var dim int
		_ = json.Unmarshal(vector["embedding_dim"], &dim)
		if model == "" || checksum == "" || dim <= 0 {
			return nil, fmt.Errorf("vector embedding identity incomplete")
		}
		embedding, _ = json.Marshal(struct {
			Model    string `json:"model"`
			Dim      int    `json:"dim"`
			Checksum string `json:"checksum"`
		}{model, dim, checksum})
	}
	var identityFields struct {
		Provider    string `json:"Provider"`
		ModelDigest string `json:"model_digest"`
	}
	_ = json.Unmarshal(embedding, &identityFields)
	if identityFields.Provider == "ollama" && identityFields.ModelDigest == "" {
		return nil, fmt.Errorf("ollama model digest missing from vector identity")
	}
	return embedding, nil
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return err
	}
	// Best-effort cleanup; after a successful rename the temp name no longer exists.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func VerifyCandidateIdentity(versionDir string, expected SourceIdentity, inputDigest string) error {
	return verifyCandidateIdentityContext(context.Background(), versionDir, expected, inputDigest)
}

func verifyCandidateIdentityContext(ctx context.Context, versionDir string, expected SourceIdentity, inputDigest string) error {
	if IsV2VersionDir(versionDir) {
		return verifyCandidateIdentityV2Context(ctx, versionDir, expected, inputDigest)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(versionDir, "dataset-identity.json")
	var identity DatasetIdentity
	if err := readJSON(path, &identity); err != nil {
		return fmt.Errorf("candidate identity: %w", err)
	}
	if identity.Source != expected || identity.InputDigest != inputDigest {
		return fmt.Errorf("candidate project/snapshot/input identity differs from build start")
	}
	if expected.CapturePolicyDigest != "" &&
		(expected.CapturePolicyDigest != capturePolicyDigest(expected.SourceMode) ||
			(expected.FileModePolicy != "" && expected.FileModePolicy != fileModePolicyV1) ||
			expected.SnapshotID != sourceSnapshotID(expected)) {
		return fmt.Errorf("candidate source snapshot or capture policy digest invalid")
	}
	recomputed, err := NewDatasetIdentity(identity.Source, identity.EmbeddingIdentity, identity.InputDigest)
	if err != nil || recomputed.DatasetID != identity.DatasetID {
		return fmt.Errorf("candidate dataset identity digest invalid: %v", err)
	}
	for _, engine := range []string{"graph", "vector"} {
		var fields struct {
			ProjectID           string `json:"project_id"`
			SnapshotID          string `json:"snapshot_id"`
			DatasetID           string `json:"dataset_id"`
			FileManifestDigest  string `json:"file_manifest_digest"`
			CapturePolicyDigest string `json:"capture_policy_digest"`
		}
		if err := readJSON(filepath.Join(versionDir, engine, "manifest.json"), &fields); err != nil {
			return err
		}
		if fields.ProjectID != expected.ProjectID || fields.SnapshotID != expected.SnapshotID ||
			fields.DatasetID != identity.DatasetID || fields.FileManifestDigest != expected.FileManifestDigest ||
			fields.CapturePolicyDigest != expected.CapturePolicyDigest {
			return fmt.Errorf("snapshot_mismatch: %s candidate identity differs from dataset", engine)
		}
	}
	var vector map[string]json.RawMessage
	if err := readJSON(filepath.Join(versionDir, "vector", "manifest.json"), &vector); err != nil {
		return err
	}
	embedding, err := vectorEmbeddingIdentity(vector)
	if err != nil {
		return err
	}
	fromVector, err := NewDatasetIdentity(expected, embedding, inputDigest)
	if err != nil || fromVector.DatasetID != identity.DatasetID {
		return fmt.Errorf("vector embedding identity differs from candidate dataset: %v", err)
	}
	if err := VerifyRetainedSourceContext(ctx, versionDir, expected); err != nil {
		return err
	}
	return nil
}

func verifyVersionIdentityIfPresent(versionDir string) (*DatasetIdentity, error) {
	return verifyVersionIdentityContext(context.Background(), versionDir)
}

func verifyVersionIdentityContext(ctx context.Context, versionDir string) (*DatasetIdentity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if identity := requestVerifiedIdentity(ctx, versionDir); identity != nil {
		return identity, nil
	}
	abs, absErr := filepath.Abs(versionDir)
	fingerprint, fpErr := versionFingerprint(versionDir)
	cacheable := absErr == nil && fpErr == nil
	if cacheable {
		if identity := cachedVersionIdentity(abs, fingerprint); identity != nil {
			return identity, nil
		}
	}
	fullVerifications.Add(1)
	path := filepath.Join(versionDir, "dataset-identity.json")
	var identity DatasetIdentity
	if err := readJSON(path, &identity); err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		var graph struct {
			ProjectID string `json:"project_id"`
		}
		if err := readJSON(filepath.Join(versionDir, "graph", "manifest.json"), &graph); err == nil && graph.ProjectID != "" {
			return nil, fmt.Errorf("pinned graph has no dataset identity record")
		}
		var v2m V2Manifest
		if err := readJSON(filepath.Join(versionDir, V2ManifestFilename), &v2m); err == nil && v2m.ProjectID != "" {
			return nil, fmt.Errorf("pinned v2 dataset has no dataset identity record")
		}
		return nil, nil // legacy version
	}
	if err := verifyCandidateIdentityContext(ctx, versionDir, identity.Source, identity.InputDigest); err != nil {
		return nil, err
	}
	if !IsV2VersionDir(versionDir) {
		if err := VerifyAlignment(filepath.Join(versionDir, "graph"), filepath.Join(versionDir, "vector"), nil); err != nil {
			return nil, err
		}
	}
	if cacheable {
		rememberVersionIdentity(abs, fingerprint, identity)
	}
	return &identity, nil
}

// InspectVersionIdentity classifies a version without modifying it. A nil
// identity is a readable legacy committed dataset; pinned candidates are
// checked against both engine manifests before details are returned.
func InspectVersionIdentity(versionDir string) (*DatasetIdentity, error) {
	return verifyVersionIdentityIfPresent(versionDir)
}

// InspectVersionIdentityContext is InspectVersionIdentity within a request;
// it reuses a RequestVerification carried by ctx for the same version.
func InspectVersionIdentityContext(ctx context.Context, versionDir string) (*DatasetIdentity, error) {
	return verifyVersionIdentityContext(ctx, versionDir)
}
