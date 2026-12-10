package main

// edgeKey identifies a directed package dependency from -> to using
// module-relative package paths.
type edgeKey struct {
	from string
	to   string
}

// af01TransitionalEdges enumerates transitional pkg/ -> internal/ import edges.
// Wave 5 burned down all legacy transitional edges; this map must remain empty.
var af01TransitionalEdges = map[edgeKey]bool{}

// af06TransitionalPackages enumerates pkg/ packages exempt from AF-06 gates.
// Wave 5 burned down all legacy exemptions; this map must remain empty.
var af06TransitionalPackages = map[string]bool{}

// af02TransitionalEdges enumerates transitional layer-order edges.
// Wave 5 burned down all transitional layer exemptions; this map must remain empty.
var af02TransitionalEdges = map[edgeKey]bool{}

// af04TransitionalEdges enumerates known legacy v1 migration edges from v2/storage
// allowed only while EnforceNoTransitional is false.
var af04TransitionalEdges = map[edgeKey]bool{}

// af07PermanentExemptFiles lists files that intentionally document the pack
// branding mechanism itself (aligned with scripts/check-boundaries.sh).
var af07PermanentExemptFiles = map[string]bool{
	"pkg/mcp/namespace.go": true,
}

// af07TransitionalExemptFiles lists transitional files carrying pack-level
// references until extracted into project packs (aligned with scripts/check-boundaries.sh).
var af07TransitionalExemptFiles = map[string]bool{}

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
