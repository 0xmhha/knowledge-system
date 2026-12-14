package lspenrich

import (
	"context"
	"errors"
	"iter"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

// SemanticEnricher is the minimal frontend surface required to derive
// LanguageVerifier ground-truth declarations and resolved call facts.
type SemanticEnricher interface {
	EnrichSemantic(ctx context.Context, scope spi.BuildScope, changedFiles []string) (spi.SemanticUnit, error)
}

// ComputeTruth runs fe.EnrichSemantic over scope and yields TruthFacts for all
// non-outside/non-module declarations and resolved EdgeCalls edges.
func ComputeTruth(ctx context.Context, fe SemanticEnricher, scope spi.BuildScope) (iter.Seq[spi.TruthFact], error) {
	if fe == nil {
		return nil, errors.New("lspenrich: nil semantic frontend")
	}
	unit, err := fe.EnrichSemantic(ctx, scope, nil)
	if err != nil {
		return nil, err
	}
	facts := TruthFactsFromUnit(unit)
	return func(yield func(spi.TruthFact) bool) {
		for _, f := range facts {
			if !yield(f) {
				return
			}
		}
	}, nil
}

// TruthFactsFromUnit extracts declaration and call TruthFacts from a parsed
// SemanticUnit in deterministic symbol-then-edge order.
func TruthFactsFromUnit(unit spi.SemanticUnit) []spi.TruthFact {
	var facts []spi.TruthFact
	symByID := make(map[string]model.Symbol, len(unit.Symbols))
	for _, s := range unit.Symbols {
		symByID[s.SymbolID] = s
		if s.Layer == model.LayerOutside || s.Kind == "module" {
			continue
		}
		facts = append(facts, spi.TruthFact{
			Kind:     spi.TruthFactDecl,
			SymbolID: s.SymbolID,
			DeclKind: s.Kind,
			FilePath: s.FilePath,
			Line:     s.StartLine,
			EndLine:  s.EndLine,
			Layer:    s.Layer,
		})
	}
	for _, e := range unit.Edges {
		if e.KindID != model.EdgeCalls {
			continue
		}
		srcSym := symByID[e.SrcSymbolID]
		dstSym := symByID[e.DstSymbolID]
		kind := spi.TruthFactStaticCall
		if dstSym.Layer == model.LayerOutside {
			kind = spi.TruthFactOutsideCall
		}
		facts = append(facts, spi.TruthFact{
			Kind:     kind,
			SymbolID: e.SrcSymbolID,
			TargetID: e.DstSymbolID,
			FilePath: srcSym.FilePath,
			Line:     e.Line,
			Layer:    srcSym.Layer,
			EdgeKind: e.KindID,
		})
	}
	return facts
}
