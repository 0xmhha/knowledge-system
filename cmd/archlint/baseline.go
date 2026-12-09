package main

// edgeKey identifies a directed package dependency from -> to using
// module-relative package paths.
type edgeKey struct {
	from string
	to   string
}

// af01TransitionalEdges enumerates the known legacy v1 pkg/ -> internal/
// import edges allowed only while EnforceNoTransitional is false.
// Any new pkg/ package or any new internal/ import edge has zero exceptions.
var af01TransitionalEdges = map[edgeKey]bool{
	{from: "pkg/graph/evidence", to: "internal/graph/persist"}:              true,
	{from: "pkg/graph/execflow", to: "internal/graph/concfacts"}:            true,
	{from: "pkg/graph/impact", to: "internal/graph/persist"}:                true,
	{from: "pkg/graph/mcphandlers", to: "internal/graph/concfacts"}:         true,
	{from: "pkg/graph/mcphandlers", to: "internal/graph/persist"}:           true,
	{from: "pkg/graph/mcphandlers", to: "internal/logx"}:                    true,
	{from: "pkg/graph/mcphandlers", to: "internal/retrieval/trigram"}:       true,
	{from: "pkg/graph/smartctx", to: "internal/graph/persist"}:              true,
	{from: "pkg/graph/store", to: "internal/graph/persist"}:                 true,
	{from: "pkg/vector/ckv", to: "internal/vector/embed/mock"}:              true,
	{from: "pkg/vector/ckv", to: "internal/vector/freshness"}:               true,
	{from: "pkg/vector/ckv", to: "internal/vector/manifest"}:                true,
	{from: "pkg/vector/ckv", to: "internal/vector/parse/markdown"}:          true,
	{from: "pkg/vector/ckv", to: "internal/vector/query"}:                   true,
	{from: "pkg/vector/embed/ollama", to: "internal/vector/embed/registry"}: true,
	{from: "pkg/vector/mcp", to: "internal/vector/build"}:                   true,
	{from: "pkg/vector/mcp", to: "internal/vector/filter"}:                  true,
	{from: "pkg/vector/mcp", to: "internal/vector/footprint"}:               true,
	{from: "pkg/vector/mcp", to: "internal/vector/freshness"}:               true,
	{from: "pkg/vector/mcp", to: "internal/vector/query"}:                   true,
	{from: "pkg/vector/mcp", to: "internal/vector/store/sqlitevec"}:         true,
}

// af06TransitionalPackages enumerates the legacy v1 pkg/ packages exempt from
// AF-06 LOC/fan-out gates while EnforceNoTransitional is false.
var af06TransitionalPackages = map[string]bool{
	"pkg/graph/evidence":      true,
	"pkg/graph/execflow":      true,
	"pkg/graph/impact":        true,
	"pkg/graph/mcphandlers":   true,
	"pkg/graph/smartctx":      true,
	"pkg/graph/store":         true,
	"pkg/vector/ckv":          true,
	"pkg/vector/embed/ollama": true,
	"pkg/vector/mcp":          true,
}

// af02TransitionalEdges enumerates known pre-Wave-1 layer-order and
// scope->frontend transitional edges allowed only while
// EnforceNoTransitional is false.
var af02TransitionalEdges = map[edgeKey]bool{
	// Existing scope -> frontend dependency until treesitter scope adapter moves.
	{from: "internal/scope/typescript", to: "internal/frontends/treesitter"}: true,
	// Pre-Wave-1 storage -> core model/identity dependencies before model/identity move to pkg/ L0.
	{from: "internal/storage/sqlite", to: "internal/core/identity"}: true,
	{from: "internal/storage/sqlite", to: "internal/core/model"}:    true,
	{from: "internal/storage/vector", to: "internal/core/model"}:    true,
	// Pre-Wave-1 storage/core -> retrieval/trigram dependencies before trigram moves to lower layer.
	{from: "internal/storage/sqlite", to: "internal/retrieval/trigram"}: true,
	{from: "internal/core/merge", to: "internal/retrieval/trigram"}:     true,
	// Pre-Wave-1/2 orchestrator & retrieval transitional couplings.
	{from: "internal/v2build", to: "internal/knowledge"}:           true,
	{from: "internal/retrieval/composer", to: "internal/mcp/wire"}: true,
}

// af04TransitionalEdges enumerates known legacy v1 migration edges from v2/storage
// allowed only while EnforceNoTransitional is false.
var af04TransitionalEdges = map[edgeKey]bool{
	// Removed in Wave 1 once v1 migration adapter leaves internal/storage/sqlite.
	{from: "internal/storage/sqlite", to: "internal/graph/persist"}: true,
}

// af07PermanentExemptFiles lists files that intentionally document the pack
// branding mechanism itself (aligned with scripts/check-boundaries.sh).
var af07PermanentExemptFiles = map[string]bool{
	"pkg/mcp/namespace.go": true,
}

// af07TransitionalExemptFiles lists transitional files carrying pack-level
// references until extracted into project packs (aligned with scripts/check-boundaries.sh).
var af07TransitionalExemptFiles = map[string]bool{
	"cmd/cks/domaincli/worksheet.go": true,
}

func isAF01Transitional(from, to string) bool {
	return af01TransitionalEdges[edgeKey{from: from, to: to}]
}

func isAF02Transitional(from, to string) bool {
	return af02TransitionalEdges[edgeKey{from: from, to: to}]
}

func isAF04Transitional(from, to string) bool {
	return af04TransitionalEdges[edgeKey{from: from, to: to}]
}

func isAF06Transitional(pkg string) bool {
	return af06TransitionalPackages[pkg]
}

func isAF07Exempt(relFile string, enforceNoTransitional bool) bool {
	if af07PermanentExemptFiles[relFile] {
		return true
	}
	if !enforceNoTransitional && af07TransitionalExemptFiles[relFile] {
		return true
	}
	return false
}
