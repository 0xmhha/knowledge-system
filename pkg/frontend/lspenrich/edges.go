package lspenrich

import (
	"sort"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/spi"
)

type edgeKey struct {
	src          string
	kindID       model.EdgeKindID
	dst          string
	line         int
	dispatchKind string
}

// DedupSortEdges filters invalid/self edges, normalizes missing Count and
// Provenance defaults, deduplicates by (SrcSymbolID, KindID, DstSymbolID, Line,
// DispatchKind) keeping the highest Provenance tier, and sorts the result
// deterministically across all key fields.
func DedupSortEdges(edges []spi.EdgeSpec) []spi.EdgeSpec {
	seen := make(map[edgeKey]spi.EdgeSpec, len(edges))
	for _, e := range edges {
		if e.SrcSymbolID == "" || e.DstSymbolID == "" || e.SrcSymbolID == e.DstSymbolID {
			continue
		}
		if e.Count <= 0 {
			e.Count = 1
		}
		if e.Provenance == 0 {
			e.Provenance = spi.TierASTStructural
		}
		k := edgeKey{
			src:          e.SrcSymbolID,
			kindID:       e.KindID,
			dst:          e.DstSymbolID,
			line:         e.Line,
			dispatchKind: e.DispatchKind,
		}
		if prev, dup := seen[k]; dup {
			if e.Provenance > prev.Provenance {
				seen[k] = e
			}
			continue
		}
		seen[k] = e
	}

	out := make([]spi.EdgeSpec, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SrcSymbolID != out[j].SrcSymbolID {
			return out[i].SrcSymbolID < out[j].SrcSymbolID
		}
		if out[i].KindID != out[j].KindID {
			return out[i].KindID < out[j].KindID
		}
		if out[i].DstSymbolID != out[j].DstSymbolID {
			return out[i].DstSymbolID < out[j].DstSymbolID
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].DispatchKind < out[j].DispatchKind
	})
	return out
}
