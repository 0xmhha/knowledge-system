package knowledge

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/security/execguard"
	"github.com/0xmhha/knowledge-system/pkg/security/sanitizer"
)

const (
	gitCommitStartMarker     = "<<<CKG_COMMIT_START>>>"
	gitCommitMetaEnd         = "<<<CKG_COMMIT_META_END>>>"
	defaultMaxGitCommits     = 200
	defaultGitCommandTimeout = 120 * time.Second
	maxGitLogOutputBytes     = 64 * 1024 * 1024
)

var gitRunner = execguard.NewRunner()

// runGitCommand runs git in the untrusted repoRoot. execguard adds
// --no-textconv, --no-ext-diff and --submodule=short to log, so a
// repository-selected diff driver cannot run while history is ingested.
func runGitCommand(ctx context.Context, repoRoot string, args ...string) ([]byte, error) {
	res, err := gitRunner.RunGit(ctx, repoRoot, args, execguard.Options{
		Timeout:        defaultGitCommandTimeout,
		MaxOutputBytes: maxGitLogOutputBytes,
	})
	if err != nil {
		return res.Stdout, err
	}
	return res.Stdout, nil
}

var (
	reDiffHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)
	reIncidentCommit = regexp.MustCompile(`(?i)(revert|regression|fix\s*#|deadlock|oom|oversell|race|security|leak|incident)`)
	reRegressionFix  = regexp.MustCompile(`(?i)(revert|regression|fix\s*#|bug\s*fix|hotfix|deadlock|oom|oversell|race|security|leak|incident)`)
	rePRRef          = regexp.MustCompile(`(?i)(?:merge pull request\s+#|\(#)(\d+)`)
)

// GitIngestResult holds normalized 3NF history records and hybrid vector
// chunks/links derived deterministically from git diff hunks.
type GitIngestResult struct {
	ChangeRequests []model.ChangeRequest
	SymbolChanges  []model.SymbolChange
	Chunks         []model.VectorChunk
	Links          []model.ChunkSymbolLink
}

type parsedGitCommit struct {
	fullSHA     string
	shortSHA    string
	parentSHAs  []string
	authorName  string
	authorEmail string
	committedAt int64
	subject     string
	body        string
	files       []parsedGitFileDiff
}

type parsedGitFileDiff struct {
	relPath    string
	changeKind string
	hunks      []parsedGitHunk
}

type parsedGitHunk struct {
	oldStart   int
	oldCount   int
	newStart   int
	newCount   int
	linesDelta int
}

// IngestGitHistory inspects up to maxCommits commits from repoRoot and
// deterministically intersects each unified=0 diff hunk's
// [newStart, newStart+max(1,newCount)-1] range against active symbols in that
// file [StartLine, EndLine]. Returns an empty result with nil error when
// repoRoot is not a git repository or has no commits.
func IngestGitHistory(ctx context.Context, repoRoot string, symbols []model.Symbol, maxCommits int) (GitIngestResult, error) {
	return IngestGitHistoryWithExistingParents(ctx, repoRoot, symbols, maxCommits, nil)
}

// IngestGitHistoryWithExistingParents inspects up to maxCommits commits from
// repoRoot (identical to IngestGitHistory) and additionally treats existingCRIDs
// as already-stored parent change_request IDs so incremental ingestions
// preserve parent edges across batches.
func IngestGitHistoryWithExistingParents(
	ctx context.Context,
	repoRoot string,
	symbols []model.Symbol,
	maxCommits int,
	existingCRIDs map[string]struct{},
) (GitIngestResult, error) {
	var res GitIngestResult
	repoRoot = strings.TrimSpace(repoRoot)
	if repoRoot == "" {
		return res, nil
	}
	if maxCommits <= 0 {
		maxCommits = defaultMaxGitCommits
	}

	if !isGitRepoWithCommits(ctx, repoRoot) {
		return res, nil
	}

	prefix := gitShowPrefix(ctx, repoRoot)

	formatArg := fmt.Sprintf("--format=%s%%n%%H%%x1f%%P%%x1f%%an%%x1f%%ae%%x1f%%ct%%x1f%%s%%n%%b%s",
		gitCommitStartMarker, gitCommitMetaEnd)
	out, err := runGitCommand(ctx, repoRoot,
		"log", "-n", strconv.Itoa(maxCommits),
		formatArg, "--unified=0", "--no-color", "-p",
	)
	if err != nil {
		return res, fmt.Errorf("git log in %s: %w", repoRoot, err)
	}

	commits := parseGitLogOutput(out, prefix)
	return buildGitIngestResult(commits, repoRoot, symbols, existingCRIDs, false), nil
}

// hasPendingIncrementalGitCommits checks whether repoRoot has any commits
// among the latest maxCommits whose cr_id is not yet in existingCRIDs, without
// requiring the caller to load the full workspace symbol table first.
func hasPendingIncrementalGitCommits(
	ctx context.Context,
	repoRoot string,
	maxCommits int,
	existingCRIDs map[string]struct{},
) (bool, error) {
	repoRoot = strings.TrimSpace(repoRoot)
	if repoRoot == "" {
		return false, nil
	}
	if maxCommits <= 0 {
		maxCommits = defaultMaxGitCommits
	}
	if !isGitRepoWithCommits(ctx, repoRoot) {
		return false, nil
	}
	if len(existingCRIDs) == 0 {
		return true, nil
	}

	listOut, err := runGitCommand(ctx, repoRoot, "log", "-n", strconv.Itoa(maxCommits), "--format=%H")
	if err != nil {
		return false, fmt.Errorf("git log shas in %s: %w", repoRoot, err)
	}
	for _, rawLine := range strings.Split(string(listOut), "\n") {
		sha := strings.TrimSpace(rawLine)
		if sha == "" {
			continue
		}
		if _, exists := existingCRIDs["commit:"+shortGitSHA(sha)]; !exists {
			return true, nil
		}
	}
	return false, nil
}

// IngestIncrementalGitHistory inspects up to maxCommits recent commits from
// repoRoot and ingests ONLY commits whose cr_id ("commit:<shortSHA>") is not
// already present in existingCRIDs. Parent CR links still resolve against both
// existingCRIDs and the newly ingested commits so cross-batch parent edges stay
// intact without re-diffing or re-embedding already stored commits.
func IngestIncrementalGitHistory(
	ctx context.Context,
	repoRoot string,
	symbols []model.Symbol,
	maxCommits int,
	existingCRIDs map[string]struct{},
) (GitIngestResult, error) {
	var res GitIngestResult
	repoRoot = strings.TrimSpace(repoRoot)
	if repoRoot == "" {
		return res, nil
	}
	if maxCommits <= 0 {
		maxCommits = defaultMaxGitCommits
	}
	if !isGitRepoWithCommits(ctx, repoRoot) {
		return res, nil
	}
	if len(existingCRIDs) == 0 {
		return IngestGitHistoryWithExistingParents(ctx, repoRoot, symbols, maxCommits, nil)
	}

	// Fast SHA-only scan (no -p diff) to identify commits missing from existingCRIDs.
	listOut, err := runGitCommand(ctx, repoRoot, "log", "-n", strconv.Itoa(maxCommits), "--format=%H")
	if err != nil {
		return res, fmt.Errorf("git log shas in %s: %w", repoRoot, err)
	}

	var newSHAs []string
	for _, rawLine := range strings.Split(string(listOut), "\n") {
		sha := strings.TrimSpace(rawLine)
		if sha == "" {
			continue
		}
		crID := "commit:" + shortGitSHA(sha)
		if _, exists := existingCRIDs[crID]; exists {
			continue
		}
		newSHAs = append(newSHAs, sha)
	}
	if len(newSHAs) == 0 {
		return res, nil
	}

	prefix := gitShowPrefix(ctx, repoRoot)
	formatArg := fmt.Sprintf("--format=%s%%n%%H%%x1f%%P%%x1f%%an%%x1f%%ae%%x1f%%ct%%x1f%%s%%n%%b%s",
		gitCommitStartMarker, gitCommitMetaEnd)

	const shaBatchSize = 100
	var commits []parsedGitCommit
	for start := 0; start < len(newSHAs); start += shaBatchSize {
		end := start + shaBatchSize
		if end > len(newSHAs) {
			end = len(newSHAs)
		}
		args := []string{"log", "--no-walk=unsorted", formatArg, "--unified=0", "--no-color", "-p"}
		args = append(args, newSHAs[start:end]...)
		out, err := runGitCommand(ctx, repoRoot, args...)
		if err != nil {
			return res, fmt.Errorf("git incremental log in %s: %w", repoRoot, err)
		}
		commits = append(commits, parseGitLogOutput(out, prefix)...)
	}

	return buildGitIngestResult(commits, repoRoot, symbols, existingCRIDs, true), nil
}

func buildGitIngestResult(
	commits []parsedGitCommit,
	repoRoot string,
	symbols []model.Symbol,
	existingCRIDs map[string]struct{},
	skipExisting bool,
) GitIngestResult {
	var res GitIngestResult
	if len(commits) == 0 {
		return res
	}

	symsByFile := groupSymbolsByFile(symbols)
	repoName := filepath.Base(filepath.Clean(repoRoot))
	if repoName == "." || repoName == "/" {
		repoName = ""
	}

	knownCRIDs := make(map[string]struct{}, len(commits)+len(existingCRIDs))
	for id := range existingCRIDs {
		if id != "" {
			knownCRIDs[id] = struct{}{}
		}
	}
	for _, c := range commits {
		knownCRIDs["commit:"+c.shortSHA] = struct{}{}
	}

	san := sanitizer.Default()

	for _, c := range commits {
		crID := "commit:" + c.shortSHA
		if skipExisting {
			if _, exists := existingCRIDs[crID]; exists {
				continue
			}
		}
		intentSummary := c.subject
		if strings.TrimSpace(c.body) != "" {
			intentSummary = strings.TrimSpace(c.subject + "\n\n" + c.body)
		}

		parentCRIDs := make([]string, 0, len(c.parentSHAs))
		for _, pSHA := range c.parentSHAs {
			pID := "commit:" + shortGitSHA(pSHA)
			if _, ok := knownCRIDs[pID]; ok && pID != crID {
				parentCRIDs = appendUniqueString(parentCRIDs, pID)
			}
		}

		authorRole := c.authorName
		if c.authorEmail != "" && c.authorName != "" {
			authorRole = c.authorName + " <" + c.authorEmail + ">"
		} else if c.authorEmail != "" {
			authorRole = c.authorEmail
		}

		prNum := extractPRNumber(c.subject + "\n" + c.body)

		res.ChangeRequests = append(res.ChangeRequests, model.ChangeRequest{
			CRID:          crID,
			Repo:          repoName,
			PRNumber:      prNum,
			Title:         c.subject,
			IntentSummary: intentSummary,
			IntentSource:  "commit_msg",
			AuthorRole:    authorRole,
			CommittedAt:   c.committedAt,
			ParentCRIDs:   parentCRIDs,
		})

		type symAccum struct {
			sym        model.Symbol
			changeKind string
			linesDelta int
		}
		touchedMap := make(map[string]*symAccum)
		var touchedOrder []string
		affectedFiles := make([]string, 0, len(c.files))

		for _, fd := range c.files {
			if fd.relPath != "" {
				affectedFiles = appendUniqueString(affectedFiles, fd.relPath)
			}
			fileSyms := symsByFile[fd.relPath]
			if len(fileSyms) == 0 {
				continue
			}
			for _, h := range fd.hunks {
				hStart := h.newStart
				span := h.newCount
				if span < 1 {
					span = 1
				}
				hEnd := hStart + span - 1

				for _, sym := range fileSyms {
					if sym.StartLine <= 0 || sym.EndLine < sym.StartLine {
						continue
					}
					if hStart <= sym.EndLine && hEnd >= sym.StartLine {
						acc, exists := touchedMap[sym.SymbolID]
						if !exists {
							acc = &symAccum{
								sym:        sym,
								changeKind: fd.changeKind,
							}
							touchedMap[sym.SymbolID] = acc
							touchedOrder = append(touchedOrder, sym.SymbolID)
						}
						acc.linesDelta += h.linesDelta
					}
				}
			}
		}

		combinedText := c.subject + "\n" + c.body
		rationaleSlot := "goal"
		if reIncidentCommit.MatchString(combinedText) {
			rationaleSlot = "incident"
		}
		linkRole := "changes"
		if reRegressionFix.MatchString(combinedText) {
			linkRole = "fixes_regression"
		}

		symNames := make([]string, 0, len(touchedOrder))
		primaryLang := ""
		for _, symID := range touchedOrder {
			acc := touchedMap[symID]
			if primaryLang == "" && acc.sym.Language != "" {
				primaryLang = acc.sym.Language
			}
			label := acc.sym.QualifiedName
			if label == "" {
				label = acc.sym.SimpleName
			}
			if label == "" {
				label = acc.sym.Name
			}
			if label != "" {
				symNames = appendUniqueString(symNames, label)
			}

			res.SymbolChanges = append(res.SymbolChanges, model.SymbolChange{
				SymbolID:   symID,
				CRID:       crID,
				ChangeKind: acc.changeKind,
				LinesDelta: acc.linesDelta,
			})
			res.Links = append(res.Links, model.ChunkSymbolLink{
				ChunkID:    crID,
				SymbolID:   symID,
				Role:       linkRole,
				Weight:     1.0,
				Provenance: "git_hunk",
			})
		}

		bodyText := intentSummary
		if len(affectedFiles) > 0 && strings.TrimSpace(c.body) == "" {
			bodyText = strings.TrimSpace(intentSummary + "\nFiles: " + strings.Join(affectedFiles, ", "))
		}
		primaryPath := ""
		if len(affectedFiles) > 0 {
			primaryPath = affectedFiles[0]
		}

		authorType := "deterministic"
		driftStatus := "fresh"
		if sanRes := san.ScanFields(c.subject, c.body); sanRes.Blocked {
			authorType = string(sanitizer.TrustQuarantinedUntrusted)
			driftStatus = string(sanitizer.TrustQuarantinedUntrusted)
		}

		res.Chunks = append(res.Chunks, model.VectorChunk{
			ChunkID:       crID,
			SourceKind:    "commit",
			Language:      primaryLang,
			Title:         c.subject,
			BodyText:      bodyText,
			Verified:      false,
			CreatedAt:     c.committedAt,
			ContextPrefix: formatCommitContextPrefix(c.shortSHA, affectedFiles, symNames),
			SourcePath:    primaryPath,
			CommitSHA:     c.fullSHA,
			PRNumber:      prNum,
			ValidFrom:     c.committedAt,
			RecordedAt:    c.committedAt,
			AuthorType:    authorType,
			RationaleSlot: rationaleSlot,
			DriftStatus:   driftStatus,
		})
	}

	return res
}

func isGitRepoWithCommits(ctx context.Context, repoRoot string) bool {
	out, err := runGitCommand(ctx, repoRoot, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		return false
	}
	_, err = runGitCommand(ctx, repoRoot, "rev-parse", "--verify", "HEAD")
	return err == nil
}

func gitShowPrefix(ctx context.Context, repoRoot string) string {
	out, err := runGitCommand(ctx, repoRoot, "rev-parse", "--show-prefix")
	if err != nil {
		return ""
	}
	p := filepath.ToSlash(strings.TrimSpace(string(out)))
	p = strings.TrimPrefix(p, "./")
	if p != "" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

func parseGitLogOutput(raw []byte, repoPrefix string) []parsedGitCommit {
	var commits []parsedGitCommit
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	// Allow long diff/commit lines up to 4MB.
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	const (
		stateSeekCommit = iota
		stateHeaderLine
		stateBody
		stateDiff
	)

	state := stateSeekCommit
	var cur *parsedGitCommit
	var curFile *parsedGitFileDiff
	var curHunk *parsedGitHunk
	var bodyLines []string

	flushHunk := func() {
		if curFile != nil && curHunk != nil {
			curFile.hunks = append(curFile.hunks, *curHunk)
			curHunk = nil
		}
	}
	flushFile := func() {
		flushHunk()
		if cur != nil && curFile != nil {
			if curFile.relPath != "" {
				cur.files = append(cur.files, *curFile)
			}
			curFile = nil
		}
	}
	flushCommit := func() {
		flushFile()
		if cur != nil {
			cur.body = strings.TrimSpace(strings.Join(bodyLines, "\n"))
			commits = append(commits, *cur)
			cur = nil
			bodyLines = nil
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == gitCommitStartMarker {
			flushCommit()
			cur = &parsedGitCommit{}
			bodyLines = nil
			state = stateHeaderLine
			continue
		}

		switch state {
		case stateHeaderLine:
			fields := strings.SplitN(line, "\x1f", 6)
			if len(fields) >= 6 {
				cur.fullSHA = strings.TrimSpace(fields[0])
				cur.shortSHA = shortGitSHA(cur.fullSHA)
				if fields[1] != "" {
					cur.parentSHAs = strings.Fields(fields[1])
				}
				cur.authorName = strings.TrimSpace(fields[2])
				cur.authorEmail = strings.TrimSpace(fields[3])
				if ts, err := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64); err == nil {
					cur.committedAt = ts
				}
				cur.subject = strings.TrimSpace(fields[5])
			}
			state = stateBody

		case stateBody:
			if strings.HasSuffix(line, gitCommitMetaEnd) {
				trimmed := strings.TrimSuffix(line, gitCommitMetaEnd)
				if strings.TrimSpace(trimmed) != "" {
					bodyLines = append(bodyLines, trimmed)
				}
				state = stateDiff
				continue
			}
			bodyLines = append(bodyLines, line)

		case stateDiff:
			if strings.HasPrefix(line, "diff --git ") {
				flushFile()
				curFile = &parsedGitFileDiff{
					changeKind: "modified",
					relPath:    extractRelPathFromDiffHeader(line, repoPrefix),
				}
				continue
			}
			if curFile == nil {
				continue
			}
			switch {
			case strings.HasPrefix(line, "new file mode "):
				curFile.changeKind = "added"
			case strings.HasPrefix(line, "deleted file mode "):
				curFile.changeKind = "deleted"
			case strings.HasPrefix(line, "rename to "):
				curFile.changeKind = "renamed"
				p := normalizeDiffPath(strings.TrimPrefix(line, "rename to "), repoPrefix)
				if p != "" {
					curFile.relPath = p
				}
			case strings.HasPrefix(line, "+++ "):
				rawPath := unquoteGitPath(strings.TrimPrefix(line, "+++ "))
				if rawPath != "/dev/null" {
					p := normalizeDiffPath(strings.TrimPrefix(rawPath, "b/"), repoPrefix)
					if p != "" {
						curFile.relPath = p
					}
				}
			case strings.HasPrefix(line, "--- "):
				// Keep fallback path for deleted files where +++ is /dev/null.
				rawPath := unquoteGitPath(strings.TrimPrefix(line, "--- "))
				if rawPath != "/dev/null" && curFile.relPath == "" {
					curFile.relPath = normalizeDiffPath(strings.TrimPrefix(rawPath, "a/"), repoPrefix)
				}
			case strings.HasPrefix(line, "@@ "):
				if m := reDiffHunkHeader.FindStringSubmatch(line); len(m) == 5 {
					flushHunk()
					oldStart, _ := strconv.Atoi(m[1])
					oldCount := 1
					if m[2] != "" {
						oldCount, _ = strconv.Atoi(m[2])
					}
					newStart, _ := strconv.Atoi(m[3])
					newCount := 1
					if m[4] != "" {
						newCount, _ = strconv.Atoi(m[4])
					}
					curHunk = &parsedGitHunk{
						oldStart: oldStart,
						oldCount: oldCount,
						newStart: newStart,
						newCount: newCount,
					}
				}
			case curHunk != nil && strings.HasPrefix(line, "+"):
				curHunk.linesDelta++
			case curHunk != nil && strings.HasPrefix(line, "-"):
				curHunk.linesDelta--
			}
		}
	}
	flushCommit()
	return commits
}

func extractRelPathFromDiffHeader(line, repoPrefix string) string {
	// Format: diff --git a/<path> b/<path> (or quoted "a/<path>" "b/<path>")
	rest := strings.TrimSpace(strings.TrimPrefix(line, "diff --git "))
	if idx := strings.LastIndex(rest, ` "b/`); idx >= 0 {
		candidate := unquoteGitPath(rest[idx+1:])
		return normalizeDiffPath(strings.TrimPrefix(candidate, "b/"), repoPrefix)
	}
	if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
		return normalizeDiffPath(rest[idx+3:], repoPrefix)
	}
	return ""
}

func unquoteGitPath(p string) string {
	p = strings.TrimSpace(p)
	if len(p) >= 2 && strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) {
		if u, err := strconv.Unquote(p); err == nil {
			return u
		}
		return strings.Trim(p, `"`)
	}
	return p
}

func normalizeDiffPath(p, repoPrefix string) string {
	p = unquoteGitPath(p)
	p = filepath.ToSlash(p)
	p = strings.TrimPrefix(p, "./")
	if repoPrefix != "" && strings.HasPrefix(p, repoPrefix) {
		p = strings.TrimPrefix(p, repoPrefix)
	}
	return p
}

func shortGitSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func groupSymbolsByFile(symbols []model.Symbol) map[string][]model.Symbol {
	grouped := make(map[string][]model.Symbol)
	for _, s := range symbols {
		if s.SymbolID == "" || s.FilePath == "" {
			continue
		}
		if s.Kind == "file" || s.Kind == "module" {
			continue
		}
		rel := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(s.FilePath), "./"))
		grouped[rel] = append(grouped[rel], s)
	}
	for k := range grouped {
		sort.Slice(grouped[k], func(i, j int) bool {
			return grouped[k][i].StartLine < grouped[k][j].StartLine
		})
	}
	return grouped
}

func extractPRNumber(text string) *int {
	if m := rePRRef.FindStringSubmatch(text); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return &n
		}
	}
	return nil
}

func formatCommitContextPrefix(shortSHA string, files, syms []string) string {
	parts := []string{"commit: " + shortSHA}
	if len(files) > 0 {
		limit := len(files)
		if limit > 6 {
			limit = 6
		}
		parts = append(parts, "files: "+strings.Join(files[:limit], ", "))
	}
	if len(syms) > 0 {
		limit := len(syms)
		if limit > 8 {
			limit = 8
		}
		parts = append(parts, "symbols: "+strings.Join(syms[:limit], ", "))
	}
	return strings.Join(parts, " | ")
}
