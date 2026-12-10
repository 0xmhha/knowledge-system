// Command cks-inventory-check runs the mechanical (script-checkable)
// half of the verification checklist from
// docs/domain-knowledge/shared/STATUS_LIFECYCLE.md against one
// project's domain-knowledge inventory.
//
// What it catches:
//   - schema-level: required fields, enum membership, ID/date patterns,
//     status-driven conditional fields (e.g. verified requires anchors).
//   - filename rule: every entry file is named <id>.yaml.
//   - cross-references: subsystem exists in subsystems.yaml,
//     related_concepts IDs resolve to other entries.
//   - filesystem refs: code_anchors[].file and existing_doc_ref[].file
//     exist under project.code_root.
//
// What it does not catch — those belong to the substantive (human)
// half of the checklist:
//   - whether summary text is factually correct against current code
//   - whether code_keywords actually appear in source
//   - whether invariants and pitfalls describe real behavior
//
// Usage:
//
//	cks-inventory-check -project projects/stablenet/domain-knowledge
//
// Exit codes:
//   - 0: no errors. Warnings (if any) printed to stderr.
//   - 1: at least one error issue. Errors and warnings printed to stderr.
//   - 2: usage error (missing flag, project directory unreadable).
//
// With -update-inventory the command rewrites inventory.md's count
// tables from the loaded entries; useful after a batch of edits when
// you want the dashboard to reflect reality without re-running
// cks-entry-verify per file. The rewrite leaves freeform prose
// (Conventions, Pending work, etc.) untouched.
package domaincli

import (
	"fmt"
	"os"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/store/sqlite"
)

type symbolLocation struct {
	File      string
	StartLine int
}

type domainSymbolIndex struct {
	store   *sqlite.Store
	viewGen int64
}

func openDomainSymbolIndex(graphPath string) (*domainSymbolIndex, error) {
	st, err := sqlite.OpenReadOnly(graphPath)
	if err != nil {
		return nil, err
	}
	vg, err := st.ActiveViewGen()
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	return &domainSymbolIndex{store: st, viewGen: vg}, nil
}

func (idx *domainSymbolIndex) close() error {
	if idx == nil || idx.store == nil {
		return nil
	}
	return idx.store.Close()
}

func (idx *domainSymbolIndex) findSymbol(sym string) ([]symbolLocation, error) {
	syms, err := idx.store.FindSymbolsByQName(idx.viewGen, sym, 100)
	if err != nil {
		return nil, err
	}
	if len(syms) == 0 {
		simple := sym
		if dot := strings.LastIndex(sym, "."); dot >= 0 && dot+1 < len(sym) {
			simple = sym[dot+1:]
		}
		cands, err := idx.store.FindSymbolsBySimpleName(idx.viewGen, simple, "", false, 200)
		if err != nil {
			return nil, err
		}
		for _, s := range cands {
			if sym == simple || s.QualifiedName == sym || strings.HasSuffix(s.QualifiedName, "."+sym) || s.Name == sym {
				syms = append(syms, s)
			}
		}
	}
	out := make([]symbolLocation, 0, len(syms))
	for _, s := range syms {
		fp := s.FilePath
		if fp == "" && s.FileID > 0 {
			if fb, ok, err := idx.store.GetFileBlob(idx.viewGen, s.FileID); err == nil && ok {
				fp = fb.FilePath
			}
		}
		out = append(out, symbolLocation{File: fp, StartLine: s.StartLine})
	}
	return out, nil
}

// checkDefAnchorResolution opens the ckg graph and verifies that every def
// code-anchor's symbol resolves to exactly one definition. Returns the number
// of errors found (0 when clean or when a symbol is absent — absence is a
// warning, not a hard error, since the graph may lag the entries). loc anchors
// are skipped: they intentionally point inside a symbol, not at a definition.
func checkDefAnchorResolution(w *os.File, p *domainProject, graphPath string) (errors, warnings int) {
	idx, err := openDomainSymbolIndex(graphPath)
	if err != nil {
		_, _ = fmt.Fprintf(w, "(project): error: : open ckg graph %q: %v\n", graphPath, err)
		return 1, 0
	}
	defer func() { _ = idx.close() }() // read-only graph handle; nothing to flush

	for _, id := range p.entryIDsSorted() {
		e := p.Entries[id]
		for _, a := range e.CodeAnchors {
			if a.resolvedKind() != anchorKindDef || a.Symbol == "" {
				continue
			}
			cits, err := idx.findSymbol(a.Symbol)
			if err != nil {
				_, _ = fmt.Fprintf(w, "%s: error: %s: FindSymbol %q: %v\n", a.File, id, a.Symbol, err)
				errors++
				continue
			}
			// File-aware: an anchor pins file + symbol + line, so uniqueness is
			// judged WITHIN the anchor's file. A short symbol like "API.Status"
			// is globally ambiguous (clique vs wbft backend) but unique in its
			// file; scoping to a.File avoids that false positive. Distinct
			// definitions are counted by start line within the file.
			seen := map[string]struct{}{}
			for _, c := range cits {
				if c.File != a.File {
					continue
				}
				seen[fmt.Sprintf("%d", c.StartLine)] = struct{}{}
			}
			switch len(seen) {
			case 0:
				warnings++
				_, _ = fmt.Fprintf(w, "%s: warning: %s: def anchor symbol %q does not resolve in its file (renamed/moved, graph lag, or a symbol form ckg does not store)\n", a.File, id, a.Symbol)
			case 1:
				// unique within the file — the def contract holds.
			default:
				_, _ = fmt.Fprintf(w, "%s: error: %s: def anchor symbol %q resolves to %d definitions in the same file; qualify it\n", a.File, id, a.Symbol, len(seen))
				errors++
			}
		}
	}
	return errors, warnings
}

// reportIssues prints each issue in compiler-error format
// (<file>: <severity>: <entry-id>: <message>) and returns the counts.
// Grouping by entry would read nicer for humans, but the flat form is
// easier to grep and matches the style most editors highlight as a
// jump-to-line link.
func reportIssues(w *os.File, issues []domainIssue) (errors, warnings int) {
	for _, iss := range issues {
		file := iss.File
		if file == "" {
			file = "(project)"
		}
		switch iss.Severity {
		case severityError:
			errors++
			_, _ = fmt.Fprintf(w, "%s: error: %s: %s\n", file, iss.EntryID, iss.Message)
		case severityWarning:
			warnings++
			_, _ = fmt.Fprintf(w, "%s: warning: %s: %s\n", file, iss.EntryID, iss.Message)
		}
	}
	return errors, warnings
}
