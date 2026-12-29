package viewerapi

import (
	"fmt"
	"strings"

	"github.com/0xmhha/knowledge-system/pkg/model"
	"github.com/0xmhha/knowledge-system/pkg/vector"
)

// lineRange is a 1-based inclusive line range. The zero value means that the
// lines are unknown.
type lineRange struct {
	start int
	end   int
}

// symbolLocation is where the graph found a symbol.
type symbolLocation struct {
	file  string
	lines lineRange
}

// linesIn returns the lines of the symbol inside file. A symbol that the graph
// found in another file has no known lines in this one.
func (l symbolLocation) linesIn(file string) lineRange {
	if l.lines.start <= 0 || l.file != file {
		return lineRange{}
	}
	return l.lines
}

func locationOf(sym model.Symbol) symbolLocation {
	return symbolLocation{file: sym.FilePath, lines: lineRange{start: sym.StartLine, end: sym.EndLine}}
}

// symbolLocations maps symbol IDs to their locations.
type symbolLocations map[string]symbolLocation

// linesOf returns the lines of the symbol that the chunk was built from.
func (m symbolLocations) linesOf(chunkID, file string) lineRange {
	symbolID, ok := strings.CutPrefix(chunkID, vector.CodeChunkIDPrefix)
	if !ok {
		return lineRange{}
	}
	return m[symbolID].linesIn(file)
}

// listSymbolLocations reads every symbol location of viewGen with one query,
// for callers that need the lines of all chunks.
func (s *Server) listSymbolLocations(viewGen int64) (symbolLocations, error) {
	if s.cfg.Graph == nil {
		return nil, nil
	}
	syms, err := s.cfg.Graph.ListSymbols(viewGen)
	if err != nil {
		return nil, fmt.Errorf("list symbol locations: %w", err)
	}
	locations := make(symbolLocations, len(syms))
	for _, sym := range syms {
		locations[sym.SymbolID] = locationOf(sym)
	}
	return locations, nil
}

// findChunkLines returns the lines of the symbol that ch was built from with an
// indexed lookup, for callers that need the lines of a few chunks.
func (s *Server) findChunkLines(viewGen int64, ch model.VectorChunk) (lineRange, error) {
	symbolID, ok := strings.CutPrefix(ch.ChunkID, vector.CodeChunkIDPrefix)
	if !ok || s.cfg.Graph == nil {
		return lineRange{}, nil
	}
	sym, found, err := s.cfg.Graph.GetSymbolByID(viewGen, symbolID)
	if err != nil {
		return lineRange{}, fmt.Errorf("find lines of chunk %q: %w", ch.ChunkID, err)
	}
	if !found {
		return lineRange{}, nil
	}
	return locationOf(sym).linesIn(ch.SourcePath), nil
}
