//go:build !race

package cks_test

import "time"

// ontologyWarmOverheadSLA is the TS-28C budget for warm ontology expansion
// overhead on Locate (p50).
const ontologyWarmOverheadSLA = 15 * time.Millisecond
