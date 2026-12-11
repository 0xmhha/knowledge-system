package setup

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ExtraDocumentRoots selects ordinary operator-owned Markdown inputs. These
// are byte-pinned documents, not verified semantic exports or policy records.
func ExtraDocumentRoots(o Options) ([]string, error) {
	if len(o.DocumentCorpora) > 16 {
		return nil, fmt.Errorf("at most 16 document corpora may be selected")
	}
	seen := map[string]bool{}
	existingRoots := []string{o.SemanticCorpus}
	if o.FlowCorpus != "" {
		existingRoots = append(existingRoots, filepath.Dir(o.FlowCorpus))
	}
	for _, root := range existingRoots {
		if root != "" {
			abs, err := filepath.Abs(root)
			if err != nil {
				return nil, err
			}
			seen[abs] = true
		}
	}
	if o.DomainKnowledge != "" {
		abs, err := filepath.Abs(o.DomainCorpusDir())
		if err != nil {
			return nil, err
		}
		seen[abs] = true
	}
	var roots []string
	for _, root := range o.DocumentCorpora {
		if strings.TrimSpace(root) == "" || len(root) > 4096 {
			return nil, fmt.Errorf("invalid document corpus root")
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		if seen[abs] {
			return nil, fmt.Errorf("duplicate document corpus root")
		}
		seen[abs] = true
		roots = append(roots, abs)
	}
	return roots, nil
}

// RetainedDocumentRoots must match CKV's docs-first, optional-flow-last order.
// Both CLI setup and registered maintenance use this one origin ordering.
func RetainedDocumentRoots(o Options) ([]string, error) {
	extra, err := ExtraDocumentRoots(o)
	if err != nil {
		return nil, err
	}
	var roots []string
	if o.DomainKnowledge != "" {
		roots = append(roots, o.DomainCorpusDir())
	}
	if o.SemanticCorpus != "" {
		roots = append(roots, o.SemanticCorpus)
	}
	roots = append(roots, extra...)
	if o.FlowCorpus != "" {
		root, duplicate := filepath.Dir(o.FlowCorpus), false
		for _, existing := range roots {
			duplicate = duplicate || filepath.Clean(existing) == filepath.Clean(root)
		}
		if !duplicate {
			roots = append(roots, root)
		}
	}
	return roots, nil
}
