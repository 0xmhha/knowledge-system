// Package score re-exports graph ranking (Provenance-Weighted HITS,
// Query-Seeded Personalized PageRank), precomputed Depth-1..3 reverse
// reachability, and ALT shortest-path search from
// github.com/0xmhha/knowledge-system/pkg/graph for backward compatibility
// with internal callers.
package score

import (
	"github.com/0xmhha/knowledge-system/internal/core/model"
	pkggraph "github.com/0xmhha/knowledge-system/pkg/graph"
)

const (
	// UnreachableDist marks an unreachable landmark distance in uint16 landmark tables.
	UnreachableDist uint16 = pkggraph.UnreachableDist

	// DefaultMaxD2 caps stored depth-2 reverse dependents per symbol.
	DefaultMaxD2 = pkggraph.DefaultMaxD2

	// DefaultNumLandmarks is the default number of farthest-first ALT landmarks.
	DefaultNumLandmarks = pkggraph.DefaultNumLandmarks
)

// Type aliases re-exported from pkg/graph.
type (
	HITSResult   = pkggraph.HITSResult
	HITSOptions  = pkggraph.HITSOptions
	PPROptions   = pkggraph.PPROptions
	ReachOptions = pkggraph.ReachOptions
)

// ProvenanceTierWeight returns the reliability weight in [0, 1] for a
// ProvenanceTier and optional edge dispatchKind.
func ProvenanceTierWeight(tier model.ProvenanceTier, dispatchKind string) float64 {
	return pkggraph.ProvenanceTierWeight(tier, dispatchKind)
}

// DefaultHITSOptions returns the recommended production-only HITS defaults.
func DefaultHITSOptions() HITSOptions {
	return pkggraph.DefaultHITSOptions()
}

// ComputeHITS runs regularized L2-normalized HITS over production symbols
// keyed by compact int64 SymPK.
func ComputeHITS(symbols []model.Symbol, edges []model.Edge, iters int) HITSResult {
	return pkggraph.ComputeHITS(symbols, edges, iters)
}

// ComputeHITSWithOptions runs regularized L2-normalized HITS with explicit options.
func ComputeHITSWithOptions(symbols []model.Symbol, edges []model.Edge, opts HITSOptions) HITSResult {
	return pkggraph.ComputeHITSWithOptions(symbols, edges, opts)
}

// DefaultPPROptions returns the recommended defaults for production-first
// query-seeded Personalized PageRank.
func DefaultPPROptions() PPROptions {
	return pkggraph.DefaultPPROptions()
}

// ComputePPR runs query-seeded Personalized PageRank within opts.MaxHops
// provenance-weighted bidirectional hops of seeds, keyed by SymPK.
func ComputePPR(symbols []model.Symbol, edges []model.Edge, seeds map[int64]float64, opts PPROptions) map[int64]float64 {
	return pkggraph.ComputePPR(symbols, edges, seeds, opts)
}

// DefaultReachOptions returns the production-only defaults matching reach_index.
func DefaultReachOptions() ReachOptions {
	return pkggraph.DefaultReachOptions()
}

// PackPKs encodes a slice of int64 SymPKs as compact little-endian uint64 bytes.
func PackPKs(pks []int64) []byte {
	return pkggraph.PackPKs(pks)
}

// UnpackPKs decodes little-endian uint64 bytes back into a slice of int64 SymPKs.
func UnpackPKs(b []byte) []int64 {
	return pkggraph.UnpackPKs(b)
}

// PackPKsVarint encodes PKs using unsigned varints for compact transport.
func PackPKsVarint(pks []int64) []byte {
	return pkggraph.PackPKsVarint(pks)
}

// UnpackPKsVarint decodes a varint-encoded PK slice produced by PackPKsVarint.
func UnpackPKsVarint(b []byte) []int64 {
	return pkggraph.UnpackPKsVarint(b)
}

// PackLandmarkDists encodes uint16 landmark distances as little-endian bytes.
func PackLandmarkDists(dists []uint16) []byte {
	return pkggraph.PackLandmarkDists(dists)
}

// UnpackLandmarkDists decodes little-endian uint16 landmark distances.
func UnpackLandmarkDists(b []byte) []uint16 {
	return pkggraph.UnpackLandmarkDists(b)
}

// ComputeReachIndex precomputes Depth-1..3 reverse dependents and ALT landmarks.
func ComputeReachIndex(viewGen int64, symbols []model.Symbol, edges []model.Edge, opts ReachOptions) []model.ReachEntry {
	return pkggraph.ComputeReachIndex(viewGen, symbols, edges, opts)
}

// ALTSearchPath finds a shortest directed path from srcPK to dstPK in adj using ALT A*.
func ALTSearchPath(adj map[int64][]int64, reachByPK map[int64]model.ReachEntry, srcPK, dstPK int64, maxExpanded int) (path []int64, expanded int, found bool) {
	return pkggraph.ALTSearchPath(adj, reachByPK, srcPK, dstPK, maxExpanded)
}
