package domaincli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type domainExportResult struct {
	EntriesWritten int
	DocsCopied     int
	Warnings       []string
}

var embeddableEntryStatuses = map[string]bool{
	"verified":           true,
	"needs_verification": true,
}

func renderDomainEntryMarkdown(e domainEntry, p *domainProject) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", e.Title)

	subName := e.Subsystem
	if s, ok := p.Subsystems[e.Subsystem]; ok && s.Name != "" {
		subName = fmt.Sprintf("%s (%s)", e.Subsystem, s.Name)
	}
	fmt.Fprintf(&b, "**Status:** %s · **Subsystem:** %s · **Type:** %s\n\n", e.Status, subName, e.KnowledgeType)

	if strings.TrimSpace(e.Summary) != "" {
		fmt.Fprintf(&b, "%s\n\n", strings.TrimRight(e.Summary, "\n"))
	}
	if len(e.Invariants) > 0 {
		b.WriteString("## Invariants\n")
		for _, s := range e.Invariants {
			fmt.Fprintf(&b, "- %s\n", s)
		}
		b.WriteString("\n")
	}
	if len(e.Pitfalls) > 0 {
		b.WriteString("## Pitfalls\n")
		for _, s := range e.Pitfalls {
			fmt.Fprintf(&b, "- %s\n", s)
		}
		b.WriteString("\n")
	}
	if len(e.CodeAnchors) > 0 {
		b.WriteString("## Code anchors\n")
		for _, a := range e.CodeAnchors {
			line := "- `" + a.File + "`"
			if a.resolvedKind() == anchorKindLoc {
				if a.EnclosingSymbol != "" {
					line += " in " + a.EnclosingSymbol
				} else if a.Symbol != "" {
					line += " in " + a.Symbol
				}
				if a.Line > 0 {
					line += fmt.Sprintf(":%d", a.Line)
				}
				line += " (loc)"
			} else {
				if a.Symbol != "" {
					line += " " + a.Symbol
				}
				if a.Line > 0 {
					line += fmt.Sprintf(":%d", a.Line)
				}
			}
			if a.Reason != "" {
				line += " — " + a.Reason
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
	}
	aliases := append([]string{}, e.KoreanAliases...)
	aliases = append(aliases, e.EnglishAliases...)
	aliases = append(aliases, e.CodeKeywords...)
	if len(aliases) > 0 {
		fmt.Fprintf(&b, "## Aliases\n%s\n\n", strings.Join(aliases, ", "))
	}
	if len(e.RelatedConcepts) > 0 {
		rel := append([]string{}, e.RelatedConcepts...)
		sort.Strings(rel)
		fmt.Fprintf(&b, "## Related\n%s\n", strings.Join(rel, ", "))
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

func exportDomainProject(p *domainProject, outDir string) (domainExportResult, error) {
	var res domainExportResult
	if outDir != "" {
		if err := os.RemoveAll(outDir); err != nil {
			return res, fmt.Errorf("domain export: sweep %s: %w", outDir, err)
		}
	}
	entriesDir := filepath.Join(outDir, "entries")
	if err := os.MkdirAll(entriesDir, 0o755); err != nil {
		return res, fmt.Errorf("domain export: mkdir entries: %w", err)
	}
	for _, id := range p.entryIDsSorted() {
		e := p.Entries[id]
		if !embeddableEntryStatuses[e.Status] {
			continue
		}
		path := filepath.Join(entriesDir, e.ID+".md")
		if err := os.WriteFile(path, []byte(renderDomainEntryMarkdown(e, p)), 0o644); err != nil {
			return res, fmt.Errorf("domain export: write %s: %w", path, err)
		}
		res.EntriesWritten++
	}

	if len(p.AuthoritativeDocs) > 0 {
		docsDir := filepath.Join(outDir, "docs")
		if err := os.MkdirAll(docsDir, 0o755); err != nil {
			return res, fmt.Errorf("domain export: mkdir docs: %w", err)
		}
		for _, ad := range p.AuthoritativeDocs {
			if p.CodeRoot == "" {
				res.Warnings = append(res.Warnings, "code_root unset; skipping authoritative_docs copy")
				break
			}
			src := filepath.Join(p.CodeRoot, ad.File)
			data, err := os.ReadFile(src)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("authoritative_doc %q: %v (skipped)", ad.File, err))
				continue
			}
			dst := filepath.Join(docsDir, filepath.Base(ad.File))
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				return res, fmt.Errorf("domain export: write %s: %w", dst, err)
			}
			res.DocsCopied++
		}
	}
	return res, nil
}
