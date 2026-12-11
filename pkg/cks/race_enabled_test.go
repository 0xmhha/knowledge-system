//go:build race

package cks_test

import "time"

// ontologyWarmOverheadSLA is relaxed under -race, whose instrumentation slows
// every Locate by an order of magnitude.
const ontologyWarmOverheadSLA = 150 * time.Millisecond
